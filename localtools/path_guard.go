package localtools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/flint-way/core/platform"
)

func resolveCanonicalPath(p string) (string, error) {
	expanded := strings.TrimSpace(platform.ExpandHome(p))
	if expanded == "" {
		return "", fmt.Errorf("路径不能为空")
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	// 尝试解析符号链接（如果目标不存在，则沿父目录向上寻找最近存在的目录解析）
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath), nil
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		if realParent, err := filepath.EvalSymlinks(parent); err == nil {
			parts := append([]string{realParent}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		cur = parent
	}
	return abs, nil
}

// PathMatchesPrefix 判断 target 是否等于 prefix 或位于其子树内（路径边界感知）。
func PathMatchesPrefix(target, prefix string) bool {
	if prefix == "" {
		return false
	}
	return platform.IsSubPath(filepath.Clean(prefix), filepath.Clean(target))
}

func isRootPath(p string) bool {
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return true
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(clean)
		if vol != "" && (strings.EqualFold(clean, vol+`\`) || strings.EqualFold(clean, vol)) {
			return true
		}
	}
	return false
}

// ValidateSafeReadPath 拦截凭据目录、浏览器密钥库与 Flintway 自身配置目录。
func ValidateSafeReadPath(p string) (string, error) {
	canon, err := resolveCanonicalPath(p)
	if err != nil {
		return "", err
	}
	low := strings.ToLower(filepath.ToSlash(canon))

	// 1. Flintway 自身配置与凭据目录（保护 mcp_servers.json / assistant.db / app_state.json）
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		flintDir := filepath.Join(cfgDir, "flintway")
		// 例外：flintway/workspace 是零绑定时的默认工作区，助理要在里面干活；
		// 其余配置/凭据文件（settings、mcp_servers、assistant.db…）仍全拦。
		if PathMatchesPrefix(canon, flintDir) && !PathMatchesPrefix(canon, filepath.Join(flintDir, "workspace")) {
			return "", fmt.Errorf("安全拦截：禁止访问 Flintway 自身配置与凭据目录")
		}
	}

	// 2. 用户敏感密钥/凭据目录
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		sensitiveRel := []string{
			".ssh",
			".gnupg",
			".aws",
			".kube",
			".azure",
			".gcloud",
			".flintway",
		}
		for _, rel := range sensitiveRel {
			if PathMatchesPrefix(canon, filepath.Join(home, rel)) {
				return "", fmt.Errorf("安全拦截：禁止访问敏感凭据目录 (%s)", rel)
			}
		}
	}

	// 3. 浏览器用户数据与密码库路径
	for _, marker := range []string{
		"/google/chrome/user data",
		"/microsoft/edge/user data",
		"/mozilla/firefox/profiles",
	} {
		if strings.Contains(low, marker) {
			return "", fmt.Errorf("安全拦截：禁止访问浏览器凭据数据目录")
		}
	}

	return canon, nil
}

// ValidateSafeWritePath 在 ValidateSafeReadPath 基础上，禁止向系统核心目录与磁盘根目录写入/修改。
func ValidateSafeWritePath(p string) (string, error) {
	canon, err := ValidateSafeReadPath(p)
	if err != nil {
		return "", err
	}
	if isRootPath(canon) {
		return "", fmt.Errorf("安全拦截：禁止直接对磁盘/系统根目录执行写入或变更 (%s)", canon)
	}

	if runtime.GOOS == "windows" {
		sysRoots := []string{
			os.Getenv("SystemRoot"),
			os.Getenv("WINDIR"),
			os.Getenv("ProgramFiles"),
			os.Getenv("ProgramFiles(x86)"),
			os.Getenv("ProgramData"),
		}
		if len(canon) >= 2 && canon[1] == ':' {
			drv := canon[:2] + `\`
			sysRoots = append(sysRoots,
				filepath.Join(drv, "Windows"),
				filepath.Join(drv, "Program Files"),
				filepath.Join(drv, "Program Files (x86)"),
				filepath.Join(drv, "ProgramData"),
				filepath.Join(drv, "$Recycle.Bin"),
				filepath.Join(drv, "System Volume Information"),
			)
		}
		for _, sr := range sysRoots {
			if strings.TrimSpace(sr) != "" && PathMatchesPrefix(canon, sr) {
				return "", fmt.Errorf("安全拦截：禁止修改系统受保护目录 (%s)", sr)
			}
		}
	} else {
		for _, sr := range []string{"/etc", "/usr", "/bin", "/sbin", "/boot", "/dev", "/proc", "/sys", "/System", "/Library"} {
			if PathMatchesPrefix(canon, sr) {
				return "", fmt.Errorf("安全拦截：禁止修改系统受保护目录 (%s)", sr)
			}
		}
	}

	return canon, nil
}

// ValidateSafeDirectoryOp 用于批处理、自动归档与知识库索引目录校验：
// 除系统目录与根目录外，还禁止直接对裸用户主目录 (~) 整盘扫荡。
func ValidateSafeDirectoryOp(dir string) (string, error) {
	canon, err := ValidateSafeWritePath(dir)
	if err != nil {
		return "", err
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if homeCanon, hErr := resolveCanonicalPath(home); hErr == nil {
			if strings.EqualFold(filepath.Clean(canon), filepath.Clean(homeCanon)) {
				return "", fmt.Errorf("安全拦截：禁止直接对整个用户主目录执行批量扫描/整理，请指定具体子目录（如 Downloads / Documents）")
			}
		}
	}
	return canon, nil
}

// ValidateSafeOpenPath 校验场景宏 open_path 目标，禁止直接拉起可执行脚本/二进制。
func ValidateSafeOpenPath(p string) (string, error) {
	canon, err := ValidateSafeReadPath(p)
	if err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(canon))
	switch ext {
	case ".exe", ".bat", ".cmd", ".ps1", ".vbs", ".vbe", ".js", ".jse", ".wsf", ".msi", ".scr", ".com":
		return "", fmt.Errorf("安全拦截：open_path 仅允许打开目录或文档，禁止直接执行 %s 文件", ext)
	}
	return canon, nil
}

// IsProtectedProcessName 判断目标进程是否为禁止关闭的系统关键进程或自身进程。
func IsProtectedProcessName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".exe")
	switch n {
	case "", "system", "idle", "registry", "smss", "csrss", "wininit", "winlogon",
		"services", "lsass", "svchost", "dwm", "explorer", "taskmgr", "spoolsv",
		"searchindexer", "securityhealthservice", "msmpeng", "audiodg", "fontdrvhost",
		"flintway", "app":
		return true
	default:
		return false
	}
}

// ValidateSafeHotkey 校验场景宏 send_hotkey 快捷键序列，拦截高危系统组合键与注入特征。
func ValidateSafeHotkey(seq string) error {
	s := strings.TrimSpace(seq)
	if s == "" {
		return fmt.Errorf("快捷键不能为空")
	}
	if len(s) > 24 || strings.ContainsAny(s, "\r\n;`$|&") {
		return fmt.Errorf("安全拦截：快捷键包含非法字符或长度超限")
	}
	low := strings.ToLower(s)
	for _, blocked := range []string{"%{f4}", "^%{del}", "^%{esc}", "#{r}", "#{l}"} {
		if strings.Contains(low, blocked) {
			return fmt.Errorf("安全拦截：禁止通过快捷键宏发送高危系统组合键 (%s)", blocked)
		}
	}
	return nil
}
