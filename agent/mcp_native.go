//go:build !js

package agent

// 本文件是 MCP 客户端的原生平台实现（stdio 子进程 + 远程 Streamable
// HTTP），是 agent 包内唯一 import mark3labs/mcp-go 与 core/mcp 的文件。
// js/wasm 构建时整文件排除，见 mcp_wasm.go 的桩实现。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	mcpclient "github.com/flint-way/core/mcp"
)

// ---------- MCP client ----------

// MCPClient 是基于 mcp-go SDK 的 stdio MCP 客户端（仅原生平台）。
type MCPClient struct {
	conn       *client.Client
	serverInfo *ServerInfo
	tools      []MCPTool

	closeOnce sync.Once
}

var _ MCPCaller = (*MCPClient)(nil)

func newMCPClient(ctx context.Context, command string, args []string) (*MCPClient, error) {
	conn, err := client.NewStdioMCPClient(command, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("start mcp client: %w", err)
	}

	c := &MCPClient{conn: conn}

	// 1. initialize（SDK 内部会自动发 notifications/initialized）
	initResult, err := conn.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcpProtocolVersion,
			Capabilities:    mcp.ClientCapabilities{},
			ClientInfo: mcp.Implementation{
				Name:    mcpClientName,
				Version: mcpClientVersion,
			},
		},
	})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	c.serverInfo = &ServerInfo{
		Name:    initResult.ServerInfo.Name,
		Version: initResult.ServerInfo.Version,
	}
	slog.Info("MCP 服务初始化", "server", initResult.ServerInfo.Name, "version", initResult.ServerInfo.Version)

	// 2. tools/list
	listResult, err := conn.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("tools/list: %w", err)
	}
	for _, t := range listResult.Tools {
		params := map[string]interface{}{}
		if schema, err := t.InputSchemaJSON(); err == nil && len(schema) > 0 {
			_ = json.Unmarshal(schema, &params)
		}
		c.tools = append(c.tools, MCPTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: params,
		})
	}
	slog.Info("MCP 工具列表", "count", len(listResult.Tools))
	return c, nil
}

// Tools 返回服务端暴露的工具
func (c *MCPClient) Tools() []MCPTool {
	return c.tools
}

// Call 调用服务端工具
func (c *MCPClient) Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("tool name 不能为空")
	}
	result, err := c.conn.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      name,
			Arguments: arguments,
		},
	})
	if err != nil {
		return "", fmt.Errorf("call tool %s: %w", name, err)
	}
	if result.IsError {
		text := contentText(result.Content)
		return "", fmt.Errorf("mcp tool %s error: %s", name, text)
	}
	return contentText(result.Content), nil
}

// Close 关闭 MCP 连接
func (c *MCPClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.conn != nil {
			err = c.conn.Close()
		}
	})
	return err
}

// contentText 把 MCP 返回的 content 数组拼成可读文本
func contentText(contents []mcp.Content) string {
	var parts []string
	for _, c := range contents {
		if tc, ok := c.(mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// EnableMCP 启动一个 MCP 服务进程，把它暴露的所有工具注册进主 Agent。
// command 为 MCP 服务的可执行路径（如 npx @modelcontextprotocol/server-filesystem /tmp）。
// 若启动失败，只记警告不阻断 Agent。
func (a *Agent) EnableMCP(command string, args ...string) error {
	if a.registry == nil {
		return fmt.Errorf("Agent 注册中心未初始化")
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpInitTimeout)
	defer cancel()
	mcpClient, err := newMCPClient(ctx, command, args)
	if err != nil {
		return fmt.Errorf("启动 MCP 客户端: %w", err)
	}
	a.mcpMu.Lock()
	a.mcpClosers = append(a.mcpClosers, mcpClient)
	a.mcpMu.Unlock()
	for _, t := range mcpClient.Tools() {
		w := &MCPToolWrapper{
			client: mcpClient,
			name:   t.Name,
			desc:   t.Description,
			schema: t.InputSchema,
		}
		if err := a.Register(w); err != nil {
			slog.Warn("MCP 工具注册跳过", "tool", t.Name, "err", err)
			continue
		}
		slog.Info("MCP 工具已注册", "tool", t.Name)
	}
	slog.Info("MCP 接入完成", "server", mcpClient.serverInfo.Name, "tools", len(mcpClient.Tools()))
	return nil
}

// EnableRemoteMCP 连接远程 Streamable HTTP (SSE) MCP 服务并注册其全部工具。
// 仅原生平台提供：参数类型 core/mcp.HTTPConfig 依赖 mcp-go，wasm 构建
// 不包含本方法（见 mcp.go 包注释）。
func (a *Agent) EnableRemoteMCP(ctx context.Context, cfg mcpclient.HTTPConfig) (int, error) {
	if a.registry == nil {
		return 0, fmt.Errorf("Agent 注册中心未初始化")
	}
	cli, err := mcpclient.NewHTTPClient(ctx, cfg)
	if err != nil {
		return 0, err
	}
	a.mcpMu.Lock()
	a.mcpClosers = append(a.mcpClosers, cli)
	a.mcpMu.Unlock()

	registered := 0
	for _, spec := range cli.Tools() {
		if err := a.Register(mcpclient.NewToolWrapper(cli, spec)); err != nil {
			slog.Warn("远程 MCP 工具注册跳过", "tool", spec.Name, "err", err)
			continue
		}
		registered++
	}
	return registered, nil
}
