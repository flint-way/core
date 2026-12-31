//go:build darwin || linux

package localtools

import (
	"errors"
	"os/exec"
	"syscall"
)

// ProcessTree 在 Darwin/Linux 上用独立进程组管理整棵子进程树：
// 根进程 Setpgid 后，其子孙默认留在同一进程组，信号发给负 pid
// 即覆盖整组（主动 setsid 逃逸者除外，与 core platform 同口径）。
type ProcessTree struct {
	cmd *exec.Cmd
}

// PrepareProcessTree 在 cmd.Start 前调用：配置进程组，并把
// CommandContext 的取消动作改为整组强杀（默认只杀根进程，
// 孙进程会变孤儿继续占端口/文件）。
func PrepareProcessTree(cmd *exec.Cmd) *ProcessTree {
	t := &ProcessTree{cmd: cmd}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error { return t.Kill() }
	return t
}

// Attach 在 cmd.Start 后调用；Unix 进程组在 fork 时即生效，无事可做。
func (t *ProcessTree) Attach() error { return nil }

func (t *ProcessTree) signalGroup(sig syscall.Signal) error {
	if t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-t.cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil // 整组已退出
	}
	return err
}

// Terminate 向整组发 SIGTERM，给子进程清理机会（调用方负责宽限后 Kill）。
func (t *ProcessTree) Terminate() error { return t.signalGroup(syscall.SIGTERM) }

// Kill 强杀整组。
func (t *ProcessTree) Kill() error { return t.signalGroup(syscall.SIGKILL) }

// Release 根进程退出后回收：组内若还有残留成员（根退出但孙进程
// 还活着、还握着 stdout 管道），强杀之，避免孤儿与管道悬挂。
// pgid 即已回收的根 pid，理论上存在 pid 复用竞态；紧随 Wait 调用
// 时窗口极小，为进程树清理的通行做法。
func (t *ProcessTree) Release() { _ = t.Kill() }
