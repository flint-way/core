// Package agent 提供对外 Model Context Protocol (MCP) 的客户端封装。
// 设计要点：
//  1. 基于 mark3labs/mcp-go SDK（stdio 传输，JSON-RPC），不再手写协议层。
//  2. 握手流程：initialize → SDK 自动发 notifications/initialized → tools/list，
//     拿到服务端工具列表后，每个工具包装成 tool.Tool 注册进主 Agent。
//  3. 超时：初始化 30s；单次工具调用可通过 MCP_CLIENT_TIMEOUT 环境变量覆盖。
//  4. 防递归：MCP 工具只是普通 tool.Tool，不会被当成 SubAgentTool。
//  5. 启动失败只记警告，不阻断 Agent。
//
// 平台隔离：本文件只放平台中立的类型/包装/配置/关闭逻辑，不 import
// mcp-go 与 core/mcp，使 js/wasm 构建不引入 MCP SDK。真正的客户端实现
// 在 mcp_native.go（!js）；wasm 下 EnableMCP 为返回错误的桩
// （mcp_wasm.go），EnableRemoteMCP 仅原生平台提供（其参数类型
// core/mcp.HTTPConfig 本身依赖 mcp-go）。
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flint-way/core/tool"
)

const (
	mcpProtocolVersion = "2024-11-05"
	mcpClientName      = "flintway"
	mcpClientVersion   = "0.1.0"
	mcpInitTimeout     = 30 * time.Second
	mcpDefaultTimeout  = 120 * time.Second
)

// MCPCaller MCP 客户端能力接口，便于测试时注入 mock
type MCPCaller interface {
	Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error)
}

// MCPTool 描述 MCP 服务端暴露的单个工具。
type MCPTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

// ServerInfo 描述 MCP 服务端元信息。
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ---------- Agent integration ----------

// MCPToolWrapper 把一个 MCP 工具包装成本地 tool.Tool，可注册进主 Agent。
type MCPToolWrapper struct {
	client MCPCaller
	name   string
	desc   string
	schema map[string]interface{}
}

var _ tool.Tool = (*MCPToolWrapper)(nil)

func (w *MCPToolWrapper) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{
		Category:    tool.CategorySystem,
		SideEffect:  true,
		DefaultTier: RiskL1Elevated,
	}
}

func (w *MCPToolWrapper) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        w.name,
		Description: w.desc,
		Parameters:  w.schema,
	}
}

func (w *MCPToolWrapper) Execute(ctx context.Context, argument string) (string, error) {
	var args map[string]interface{}
	if argument != "" {
		if err := json.Unmarshal([]byte(argument), &args); err != nil {
			return "", fmt.Errorf("参数解析失败: %w", err)
		}
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	if to := os.Getenv("MCP_CLIENT_TIMEOUT"); to != "" {
		if d, err := time.ParseDuration(to); err == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
	}
	return w.client.Call(ctx, w.name, args)
}

// MCPServerConfig 描述 mcp.json 中的单个 MCP Server 条目。
type MCPServerConfig struct {
	Name     string   `json:"name"`
	Command  string   `json:"command"`
	Args     []string `json:"args,omitempty"`
	Disabled bool     `json:"disabled,omitempty"`
}

// LoadMCPConfigs 从 ~/.flintway/mcp.json 与 <workDir>/.flintway/mcp.json 读取多 Server 配置（同名项目级覆盖全局）。
func LoadMCPConfigs(workDir string) []MCPServerConfig {
	byName := make(map[string]MCPServerConfig)
	var order []string
	var paths []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".flintway", "mcp.json"))
	}
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths, filepath.Join(workDir, ".flintway", "mcp.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg struct {
			Servers []MCPServerConfig `json:"servers"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			slog.Warn("解析 mcp.json 失败，已跳过", "path", p, "err", err)
			continue
		}
		for _, srv := range cfg.Servers {
			key := strings.TrimSpace(srv.Name)
			if key == "" {
				key = strings.TrimSpace(srv.Command)
			}
			if key == "" {
				continue
			}
			if _, exists := byName[key]; !exists {
				order = append(order, key)
			}
			byName[key] = srv
		}
	}
	out := make([]MCPServerConfig, 0, len(order))
	for _, k := range order {
		if !byName[k].Disabled && strings.TrimSpace(byName[k].Command) != "" {
			out = append(out, byName[k])
		}
	}
	return out
}

// EnableMCPServers 批量接入多个已启用的 MCP Server，返回成功挂载数。
func (a *Agent) EnableMCPServers(configs []MCPServerConfig) int {
	connected := 0
	for _, cfg := range configs {
		if cfg.Disabled || strings.TrimSpace(cfg.Command) == "" {
			continue
		}
		if err := a.EnableMCP(cfg.Command, cfg.Args...); err != nil {
			slog.Warn("MCP Server 接入失败，已跳过", "name", cfg.Name, "command", cfg.Command, "err", err)
			continue
		}
		connected++
	}
	return connected
}

// Close 优雅关闭所有已挂载的外部资源（如 MCP 服务子进程与后台任务），可安全重复调用。
func (a *Agent) Close() error {
	if a == nil {
		return nil
	}
	if a.Tasks != nil {
		a.Tasks.KillAll()
	}
	if b := a.Presenter(); b != nil {
		b.Close()
	}
	a.mcpMu.Lock()
	closers := a.mcpClosers
	a.mcpClosers = nil
	a.mcpMu.Unlock()

	a.otlpMu.Lock()
	otlp := a.otlpExporter
	a.otlpExporter = nil
	a.otlpMu.Unlock()

	var errs []error
	if otlp != nil {
		if err := otlp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, c := range closers {
		if c != nil {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := a.stores.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
