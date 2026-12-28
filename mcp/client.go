package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	einomcp "github.com/cloudwego/eino-ext/components/tool/mcp"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/flint-way/core/tool"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

const (
	DefaultProtocolVersion = "2024-11-05"
	defaultClientName      = "flintway"
	defaultClientVersion   = "0.2.0"
)

// ServerInfo 描述远端/子进程 MCP 服务端元信息。
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolSpec 描述单个 MCP 工具定义。
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Client 统一抽象 stdio 与 Streamable HTTP MCP 客户端能力。
type Client interface {
	ServerInfo() ServerInfo
	Tools() []ToolSpec
	RefreshTools(ctx context.Context) ([]ToolSpec, error)
	Call(ctx context.Context, name string, arguments map[string]any) (string, error)
	Close() error
}

// ToolWrapper 将 MCP 工具包装为标准 tool.Tool。
type ToolWrapper struct {
	client Client
	spec   ToolSpec
}

// NewToolWrapper 创建 MCP 工具包装器。
func NewToolWrapper(c Client, spec ToolSpec) *ToolWrapper {
	return &ToolWrapper{client: c, spec: spec}
}

func (w *ToolWrapper) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{
		Category:    tool.CategorySystem,
		SideEffect:  true,
		DefaultTier: "L1_ELEVATED",
	}
}

func (w *ToolWrapper) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        w.spec.Name,
		Description: w.spec.Description,
		Parameters:  w.spec.InputSchema,
	}
}

func (w *ToolWrapper) Execute(ctx context.Context, arguments string) (string, error) {
	args := map[string]any{}
	if strings.TrimSpace(arguments) != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			return "", fmt.Errorf("invalid arguments JSON for %s: %w", w.spec.Name, err)
		}
	}
	return w.client.Call(ctx, w.spec.Name, args)
}

var _ tool.Tool = (*ToolWrapper)(nil)
var _ tool.MetadataProvider = (*ToolWrapper)(nil)

// baseClient 是 stdio 与 Streamable HTTP 共用的客户端实现：
// 传输层由 mark3labs/mcp-go client 构造（见 NewStdioClient /
// NewHTTPClient），工具发现与调用经 eino-ext 的 mcp.GetTools
// 适配为 eino InvokableTool 后再映射回 ToolSpec / 纯文本结果。
type baseClient struct {
	// reconnect 在会话过期（HTTP 404）时重建传输连接；stdio 为 nil。
	reconnect func(ctx context.Context) (*client.Client, ServerInfo, error)

	// refreshMu 串行化 RefreshTools 与重连，避免并发重建连接。
	refreshMu sync.Mutex

	mu         sync.RWMutex
	conn       *client.Client
	serverInfo ServerInfo
	tools      []ToolSpec
	einoTools  map[string]einotool.InvokableTool
	// generation 每次重连递增，用于判断并发调用遇到的 404
	// 是否已被其他 goroutine 的重连解决。
	generation int
	closed     bool

	closeOnce sync.Once
	closeErr  error
}

func (c *baseClient) ServerInfo() ServerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

func (c *baseClient) Tools() []ToolSpec {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]ToolSpec(nil), c.tools...)
}

// callCapture 经 ctx 传递给 eino-ext 的 ToolCallResultHandler，
// 捕获原始 CallToolResult：eino 工具的返回值是整个结果的 JSON，
// 而 core Client.Call 的约定是只返回文本内容拼接、工具错误时
// 以文本为错误信息，故需从原始结果还原。
type callCapture struct {
	result *mcpsdk.CallToolResult
}

type callCaptureKey struct{}

func captureResult(ctx context.Context, _ string, result *mcpsdk.CallToolResult) (*mcpsdk.CallToolResult, error) {
	if capture, ok := ctx.Value(callCaptureKey{}).(*callCapture); ok {
		capture.result = result
	}
	return result, nil
}

// fetchEinoTools 经 eino-ext GetTools 发现工具，并映射为 ToolSpec。
func fetchEinoTools(ctx context.Context, conn *client.Client) ([]ToolSpec, map[string]einotool.InvokableTool, error) {
	baseTools, err := einomcp.GetTools(ctx, &einomcp.Config{
		Cli:                   conn,
		ToolCallResultHandler: captureResult,
	})
	if err != nil {
		return nil, nil, err
	}
	specs := make([]ToolSpec, 0, len(baseTools))
	byName := make(map[string]einotool.InvokableTool, len(baseTools))
	for _, bt := range baseTools {
		info, err := bt.Info(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("mcp: eino tool Info: %w", err)
		}
		def, _, err := tool.EinoToolInfoToDefinition(info)
		if err != nil {
			return nil, nil, err
		}
		params := def.Parameters
		if params == nil {
			params = map[string]any{}
		}
		specs = append(specs, ToolSpec{
			Name:        def.Name,
			Description: def.Description,
			InputSchema: params,
		})
		invokable, ok := bt.(einotool.InvokableTool)
		if !ok {
			return nil, nil, fmt.Errorf("mcp: eino tool %q is not invokable", def.Name)
		}
		byName[def.Name] = invokable
	}
	return specs, byName, nil
}

func (c *baseClient) RefreshTools(ctx context.Context) ([]ToolSpec, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	return c.refreshToolsLocked(ctx)
}

// refreshToolsLocked 调用方须持有 refreshMu。
func (c *baseClient) refreshToolsLocked(ctx context.Context) ([]ToolSpec, error) {
	conn, err := c.currentConn()
	if err != nil {
		return nil, err
	}
	specs, byName, err := fetchEinoTools(ctx, conn)
	if err != nil && c.reconnect != nil && errors.Is(err, transport.ErrSessionTerminated) {
		if rerr := c.reconnectLocked(ctx); rerr != nil {
			return nil, rerr
		}
		conn, err = c.currentConn()
		if err != nil {
			return nil, err
		}
		specs, byName, err = fetchEinoTools(ctx, conn)
	}
	if err != nil {
		return nil, fmt.Errorf("mcp: tools/list: %w", err)
	}
	c.mu.Lock()
	c.tools = specs
	c.einoTools = byName
	c.mu.Unlock()
	return append([]ToolSpec(nil), specs...), nil
}

func (c *baseClient) currentConn() (*client.Client, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, fmt.Errorf("mcp: client closed")
	}
	return c.conn, nil
}

// reconnectLocked 重建传输连接并把 eino 工具重新绑定到新连接。
// 工具规格（Tools() 可见）不在此更新，保持旧行为：会话过期重连
// 只恢复调用能力，规格仍待显式 RefreshTools 刷新。
// 调用方须持有 refreshMu。
func (c *baseClient) reconnectLocked(ctx context.Context) error {
	conn, info, err := c.reconnect(ctx)
	if err != nil {
		return err
	}
	_, byName, err := fetchEinoTools(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("mcp: tools/list: %w", err)
	}
	c.mu.Lock()
	old := c.conn
	c.conn = conn
	c.serverInfo = info
	c.einoTools = byName
	c.generation++
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// ensureReconnected 在 generation 仍为 staleGeneration 时重连一次；
// 若已有其他 goroutine 完成重连则直接返回。
func (c *baseClient) ensureReconnected(ctx context.Context, staleGeneration int) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.RLock()
	closed, generation := c.closed, c.generation
	c.mu.RUnlock()
	if closed {
		return fmt.Errorf("mcp: client closed")
	}
	if generation != staleGeneration {
		return nil
	}
	return c.reconnectLocked(ctx)
}

func (c *baseClient) lookupTool(name string) (einotool.InvokableTool, int, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.einoTools[name]
	return t, c.generation, ok
}

func (c *baseClient) Call(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("mcp: tool name is empty")
	}
	argumentsJSON := "{}"
	if len(arguments) > 0 {
		raw, err := json.Marshal(arguments)
		if err != nil {
			return "", fmt.Errorf("mcp: call tool %s: %w", name, err)
		}
		argumentsJSON = string(raw)
	}

	invokable, generation, ok := c.lookupTool(name)
	if !ok {
		// 工具不在已发现列表中时先刷新一次（服务端可能新增了工具）。
		if _, err := c.RefreshTools(ctx); err != nil {
			return "", err
		}
		invokable, generation, ok = c.lookupTool(name)
		if !ok {
			return "", fmt.Errorf("mcp: call tool %s: tool not found", name)
		}
	}

	out, err := invokeEinoTool(ctx, invokable, name, argumentsJSON)
	if err != nil && c.reconnect != nil && errors.Is(err, transport.ErrSessionTerminated) {
		if rerr := c.ensureReconnected(ctx, generation); rerr != nil {
			return "", rerr
		}
		invokable, _, ok = c.lookupTool(name)
		if !ok {
			return "", fmt.Errorf("mcp: call tool %s: tool not found", name)
		}
		out, err = invokeEinoTool(ctx, invokable, name, argumentsJSON)
	}
	return out, err
}

// invokeEinoTool 经 eino InvokableTool 调用，并把结果还原为
// core 约定的纯文本（见 callCapture）。
func invokeEinoTool(ctx context.Context, invokable einotool.InvokableTool, name, argumentsJSON string) (string, error) {
	capture := &callCapture{}
	_, err := invokable.InvokableRun(context.WithValue(ctx, callCaptureKey{}, capture), argumentsJSON)
	if capture.result != nil {
		text := extractSDKContentText(capture.result.Content)
		if capture.result.IsError {
			return "", fmt.Errorf("mcp: tool %s error: %s", name, text)
		}
		if err == nil {
			return text, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("mcp: call tool %s: %w", name, err)
	}
	return "", nil
}

func (c *baseClient) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		conn := c.conn
		c.mu.Unlock()
		if conn != nil {
			c.closeErr = conn.Close()
		}
	})
	return c.closeErr
}

func extractSDKContentText(contents []mcpsdk.Content) string {
	var parts []string
	for _, item := range contents {
		switch tc := item.(type) {
		case mcpsdk.TextContent:
			parts = append(parts, tc.Text)
		case *mcpsdk.TextContent:
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// initializeConn 对已构造（且已 Start，如需）的 mark3labs client
// 执行 initialize 握手，errPrefix 区分传输层以保持旧错误文案。
func initializeConn(ctx context.Context, conn *client.Client, protocolVersion, errPrefix string) (ServerInfo, error) {
	proto := strings.TrimSpace(protocolVersion)
	if proto == "" {
		proto = DefaultProtocolVersion
	}
	initRes, err := conn.Initialize(ctx, mcpsdk.InitializeRequest{
		Params: mcpsdk.InitializeParams{
			ProtocolVersion: proto,
			Capabilities:    mcpsdk.ClientCapabilities{},
			ClientInfo: mcpsdk.Implementation{
				Name:    defaultClientName,
				Version: defaultClientVersion,
			},
		},
	})
	if err != nil {
		return ServerInfo{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	return ServerInfo{
		Name:    initRes.ServerInfo.Name,
		Version: initRes.ServerInfo.Version,
	}, nil
}

// StdioConfig 配置本地 stdio 子进程 MCP 客户端。
type StdioConfig struct {
	Command         string
	Args            []string
	Env             []string
	ProtocolVersion string
	InitTimeout     time.Duration
}

// NewStdioClient 启动并初始化本地 stdio MCP 客户端。
func NewStdioClient(ctx context.Context, cfg StdioConfig) (Client, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("mcp: stdio command is empty")
	}
	conn, err := client.NewStdioMCPClient(cfg.Command, cfg.Env, cfg.Args...)
	if err != nil {
		return nil, fmt.Errorf("mcp: start stdio client: %w", err)
	}
	initCtx := ctx
	if cfg.InitTimeout > 0 {
		var cancel context.CancelFunc
		initCtx, cancel = context.WithTimeout(ctx, cfg.InitTimeout)
		defer cancel()
	}
	info, err := initializeConn(initCtx, conn, cfg.ProtocolVersion, "mcp: stdio initialize")
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	c := &baseClient{conn: conn, serverInfo: info}
	if _, err := c.RefreshTools(initCtx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}
