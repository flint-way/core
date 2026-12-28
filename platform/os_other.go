//go:build !linux && !darwin && !windows

package platform

import (
	"context"
	"fmt"
	"os/exec"
)

// ListPorts 在不支持系统进程查询的平台（如 js/wasm）返回明确错误。
func ListPorts(_ context.Context, _ string, _ int) (string, error) {
	return "", fmt.Errorf("查询端口失败: unsupported on this platform")
}

// ListProcesses 在不支持系统进程查询的平台（如 js/wasm）返回明确错误。
func ListProcesses(_ context.Context, _ string, _ int) (string, error) {
	return "", fmt.Errorf("查询进程失败: unsupported on this platform")
}

// ReadClipboard 在不支持系统剪贴板的平台（如 js/wasm）返回明确错误。
func ReadClipboard(_ context.Context) (string, error) {
	return "", fmt.Errorf("读取剪贴板失败: unsupported on this platform")
}

// WriteClipboard 在不支持系统剪贴板的平台（如 js/wasm）返回明确错误。
func WriteClipboard(_ context.Context, _ string) error {
	return fmt.Errorf("写入剪贴板失败: unsupported on this platform")
}

// OpenTarget 在不支持桌面打开动作的平台（如 js/wasm）返回明确错误。
func OpenTarget(_ context.Context, _ string) error {
	return fmt.Errorf("打开目标失败: unsupported on this platform")
}

// DefaultSafeCommands 在无本地 shell 的平台返回空命令白名单。
func DefaultSafeCommands() []string {
	return nil
}

// PrepareCommand 在非主流桌面/服务器平台为无操作存根。
func PrepareCommand(_ *exec.Cmd) {}

// SandboxCapability 返回当前平台 OS 沙箱能力描述。
func SandboxCapability() string {
	return "wasm-sandbox"
}

// WrapSandboxCommand 在非原生 OS 平台构造基础命令句柄并应用工作目录约束。
func WrapSandboxCommand(ctx context.Context, opts SandboxOptions, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	applySandboxBase(cmd, opts)
	return cmd
}
