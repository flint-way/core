//go:build !darwin && !linux && !windows

package localtools

import "os/exec"

// ProcessTree 在其它平台的存根：无进程组/Job Object 概念，
// 只能杀根进程（与历史行为一致）。
type ProcessTree struct {
	cmd *exec.Cmd
}

func PrepareProcessTree(cmd *exec.Cmd) *ProcessTree {
	t := &ProcessTree{cmd: cmd}
	cmd.Cancel = func() error { return t.Kill() }
	return t
}

func (t *ProcessTree) Attach() error { return nil }

func (t *ProcessTree) Terminate() error { return t.Kill() }

func (t *ProcessTree) Kill() error {
	if t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	return t.cmd.Process.Kill()
}

func (t *ProcessTree) Release() {}
