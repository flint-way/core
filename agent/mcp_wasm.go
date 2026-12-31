//go:build js && wasm

package agent

import "fmt"

// EnableMCP 在 js/wasm 下不可用：浏览器内无法启动 MCP 服务子进程，
// 且 mcp-go SDK 不应进入 wasm 产物（见 mcp_native.go）。保留同签名桩，
// 使跨平台调用方（如 EnableMCPServers）无需 build tag 即可编译，
// 运行时返回明确错误而非静默失败。
func (a *Agent) EnableMCP(command string, args ...string) error {
	return fmt.Errorf("MCP stdio 客户端在 wasm 环境不可用（command=%q）", command)
}
