//go:build linux

package platform

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// linux 沙箱等级：从强到弱逐级降级。
// 探测的必要性：bwrap 二进制存在不代表真的能跑——
// 某些 VM/容器环境里 --unshare-net 会直接失败（loopback RTM_NEWADDR），
// 甚至 bwrap 本身起不来。只查 LookPath 会假装隔离成功、命令全挂。
type linuxSandboxLevel int

const (
	levelBasic          linuxSandboxLevel = iota // 无 bwrap，仅工作目录约束
	levelBwrapNoNet                              // bwrap 文件隔离，网络未隔离（降级）
	levelBwrapFull                               // bwrap 文件 + 网络隔离
)

func (l linuxSandboxLevel) capability() string {
	switch l {
	case levelBwrapFull:
		return "linux-bubblewrap"
	case levelBwrapNoNet:
		return "linux-bubblewrap-nonet"
	default:
		return "linux-basic"
	}
}

// probeBwrapLevel 实测 bwrap 能跑到哪一级。变量形式便于测试注入。
var probeBwrapLevel = func() linuxSandboxLevel {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		return levelBasic
	}
	if runBwrapProbe(bwrapPath, true) {
		return levelBwrapFull
	}
	if runBwrapProbe(bwrapPath, false) {
		slog.Warn("bwrap 网络隔离不可用，沙箱降级为仅文件隔离", "capability", levelBwrapNoNet.capability())
		return levelBwrapNoNet
	}
	slog.Warn("bwrap 不可用，沙箱降级为 basic", "capability", levelBasic.capability())
	return levelBasic
}

var (
	probeOnce  = &sync.Once{}
	probeLevel linuxSandboxLevel
)

func sandboxLevel() linuxSandboxLevel {
	probeOnce.Do(func() { probeLevel = probeBwrapLevel() })
	return probeLevel
}

// bwrapBaseArgs 系统路径只读绑定。/lib64 是动态链接器所在路径，
// 缺了它沙箱内任何动态链接程序都 exec 不起来（usrmerge 系统）。
func bwrapBaseArgs(workDir string) []string {
	args := []string{
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/lib", "/lib",
	}
	if _, err := os.Stat("/lib64"); err == nil {
		args = append(args, "--ro-bind", "/lib64", "/lib64")
	}
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--bind", workDir, workDir,
		"--bind", "/tmp", "/tmp",
		"--chdir", workDir,
	)
	return args
}

func runBwrapProbe(bwrapPath string, unshareNet bool) bool {
	truePath, err := exec.LookPath("true")
	if err != nil {
		truePath = "/bin/true"
	}
	args := bwrapBaseArgs("/tmp")
	if unshareNet {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--", truePath)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, bwrapPath, args...).Run() == nil
}

// SandboxCapability 返回当前平台 OS 沙箱能力描述（经实测探测，含降级结果）。
func SandboxCapability() string {
	return sandboxLevel().capability()
}

// WrapSandboxCommand 在 Linux 上优先使用 bubblewrap (bwrap) 挂载只读系统路径并隔离网络；
// bwrap 实测不可用时逐级降级（去网络隔离 → basic），不假装隔离成功。
func WrapSandboxCommand(ctx context.Context, opts SandboxOptions, name string, args ...string) *exec.Cmd {
	level := sandboxLevel()
	if !opts.Bypass && level != levelBasic && strings.TrimSpace(opts.WorkDir) != "" {
		if bwrapPath, err := exec.LookPath("bwrap"); err == nil {
			bwrapArgs := bwrapBaseArgs(opts.WorkDir)
			if !opts.AllowNetwork && level == levelBwrapFull {
				bwrapArgs = append(bwrapArgs, "--unshare-net")
			}
			bwrapArgs = append(bwrapArgs, "--", name)
			bwrapArgs = append(bwrapArgs, args...)
			cmd := exec.CommandContext(ctx, bwrapPath, bwrapArgs...)
			PrepareCommand(cmd)
			return cmd
		}
	}
	cmd := exec.CommandContext(ctx, name, args...)
	applySandboxBase(cmd, opts)
	return cmd
}
