//go:build windows

package localtools

import (
	"os/exec"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcessTree 在 Windows 上用 Job Object 管理整棵子进程树。
// Windows 没有进程组信号：只杀 cmd.exe 根进程时，其子进程
// （dev server、编译器等）会变孤儿继续占端口/锁文件。
// Job Object 设置 KILL_ON_JOB_CLOSE 后：TerminateJobObject 强杀
// 整树；即使本进程被强杀/崩溃，句柄关闭也会带走整树。
type ProcessTree struct {
	cmd *exec.Cmd

	mu  sync.Mutex
	job windows.Handle // 0 = 未创建/已释放
}

// PrepareProcessTree 在 cmd.Start 前调用：预创建 Job Object，并把
// CommandContext 的取消动作改为整树强杀。创建失败不阻断启动，
// Kill 时回退 taskkill /T。
func PrepareProcessTree(cmd *exec.Cmd) *ProcessTree {
	t := &ProcessTree{cmd: cmd}
	if job, err := newKillOnCloseJob(); err == nil {
		t.job = job
	}
	cmd.Cancel = func() error { return t.Kill() }
	return t
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// Attach 在 cmd.Start 后立即调用，把根进程纳入 Job Object；之后
// 派生的子孙自动入组。Start 与 Attach 之间极短窗口内已派生的
// 子进程不会被追溯入组，Kill 时另有 taskkill /T 兜底遍历父子树。
func (t *ProcessTree) Attach() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 || t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false, uint32(t.cmd.Process.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)
	return windows.AssignProcessToJobObject(t.job, proc)
}

// Terminate Windows 无 SIGTERM 等价物（控制台 Ctrl+C 事件需共享
// 控制台且会误伤同组进程），直接整树强杀；调用方宽限逻辑对
// Windows 即「已终止，等 Wait 回收」。
func (t *ProcessTree) Terminate() error { return t.Kill() }

// Kill 强杀整树：优先 TerminateJobObject；Job 不可用（创建/入组
// 失败，如父进程已在不允许嵌套的 Job 中）时回退 taskkill /T /F
// 按父子关系遍历杀树；最后兜底杀根进程。
func (t *ProcessTree) Kill() error {
	t.mu.Lock()
	job := t.job
	t.mu.Unlock()
	if job != 0 {
		if err := windows.TerminateJobObject(job, 1); err == nil {
			return nil
		}
	}
	if t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	pid := t.cmd.Process.Pid
	if err := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run(); err == nil {
		return nil
	}
	return t.cmd.Process.Kill()
}

// Release 根进程退出后回收：关闭 Job 句柄，KILL_ON_JOB_CLOSE
// 带走仍存活的残留子孙（根退出但孙进程还握着管道/端口），
// 与 Unix 版 Release 语义一致。幂等。
func (t *ProcessTree) Release() {
	t.mu.Lock()
	job := t.job
	t.job = 0
	t.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}
