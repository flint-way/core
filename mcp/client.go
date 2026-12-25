package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/tool"
	"github.com/mark3labs/mcp-go/client"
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

// StdioConfig 配置本地 stdio 子进程 MCP 客户端。
type StdioConfig struct {
	Command         string
	Args            []string
	Env             []string
	ProtocolVersion string
	InitTimeout     time.Duration
}

type stdioClient struct {
	conn       *client.Client
	serverInfo ServerInfo
	mu         sync.RWMutex
	tools      []ToolSpec
	closeOnce  sync.Once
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
	proto := cfg.ProtocolVersion
	if proto == "" {
		proto = DefaultProtocolVersion
	}
	initRes, err := conn.Initialize(initCtx, mcpsdk.InitializeRequest{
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
		_ = conn.Close()
		return nil, fmt.Errorf("mcp: stdio initialize: %w", err)
	}

	c := &stdioClient{
		conn: conn,
		serverInfo: ServerInfo{
			Name:    initRes.ServerInfo.Name,
			Version: initRes.ServerInfo.Version,
		},
	}
	if _, err := c.RefreshTools(initCtx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *stdioClient) ServerInfo() ServerInfo { return c.serverInfo }

func (c *stdioClient) Tools() []ToolSpec {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]ToolSpec(nil), c.tools...)
}

func (c *stdioClient) RefreshTools(ctx context.Context) ([]ToolSpec, error) {
	listRes, err := c.conn.ListTools(ctx, mcpsdk.ListToolsRequest{})
	if err != nil {
		return nil, fmt.Errorf("mcp: tools/list: %w", err)
	}
	specs := make([]ToolSpec, 0, len(listRes.Tools))
	for _, t := range listRes.Tools {
		params := map[string]any{}
		if schema, sErr := t.InputSchemaJSON(); sErr == nil && len(schema) > 0 {
			_ = json.Unmarshal(schema, &params)
		}
		specs = append(specs, ToolSpec{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: params,
		})
	}
	c.mu.Lock()
	c.tools = specs
	c.mu.Unlock()
	return append([]ToolSpec(nil), specs...), nil
}

func (c *stdioClient) Call(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("mcp: tool name is empty")
	}
	res, err := c.conn.CallTool(ctx, mcpsdk.CallToolRequest{
		Params: mcpsdk.CallToolParams{
			Name:      name,
			Arguments: arguments,
		},
	})
	if err != nil {
		return "", fmt.Errorf("mcp: call tool %s: %w", name, err)
	}
	text := extractSDKContentText(res.Content)
	if res.IsError {
		return "", fmt.Errorf("mcp: tool %s error: %s", name, text)
	}
	return text, nil
}

func (c *stdioClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.conn != nil {
			err = c.conn.Close()
		}
	})
	return err
}

func extractSDKContentText(contents []mcpsdk.Content) string {
	var parts []string
	for _, item := range contents {
		if tc, ok := item.(mcpsdk.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}
