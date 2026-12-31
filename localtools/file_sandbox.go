package localtools

import (
	"fmt"
	"github.com/flint-way/core/platform"
	"os"
	"path/filepath"
)

// 支持多个允许根目录（AllowedRoots），所有操作必须落在任一根目录内。
type FileSandbox struct {
	WorkDir      string       // 相对路径解析基准（空则用 cwd）
	AllowedRoots []string     // 权限边界；为空时从 WorkDir/cwd 派生单根
	Unrestricted bool         // true 时允许访问工作区以外的全机路径（Host Profile 专用）
	History      *FileHistory // 文件写入快照历史，支持一键 /undo 回滚
}

const maxFileSize = 100 * 1024 // 默认单次读取上限 100KB

// roots 返回用于权限校验的绝对根目录列表
func (fs *FileSandbox) roots() ([]string, error) {
	if len(fs.AllowedRoots) > 0 {
		roots := make([]string, 0, len(fs.AllowedRoots))
		for _, r := range fs.AllowedRoots {
			abs, err := filepath.Abs(r)
			if err != nil {
				return nil, err
			}
			roots = append(roots, abs)
		}
		return roots, nil
	}
	base := fs.WorkDir
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	return []string{abs}, nil
}

// BaseDir 返回相对路径的解析基准目录（取首个允许根）
func (fs *FileSandbox) BaseDir() (string, error) {
	return fs.baseDir()
}

// ValidatePath 校验路径安全性，防止目录穿越与符号链接逃逸；返回目标绝对路径
func (fs *FileSandbox) ValidatePath(p string) (string, error) {
	return fs.validatePath(p)
}

// baseDir 返回相对路径的解析基准目录（取首个允许根）
func (fs *FileSandbox) baseDir() (string, error) {
	roots, err := fs.roots()
	if err != nil {
		return "", err
	}
	if len(roots) > 0 {
		return roots[0], nil
	}
	return "", fmt.Errorf("没有可用的工作目录")
}

// validatePath 校验路径安全性，防止目录穿越与符号链接逃逸；Unrestricted 模式下允许全机路径。
func (fs *FileSandbox) validatePath(p string) (string, error) {
	p = platform.ExpandHome(p)

	var targetAbs string
	var err error
	if filepath.IsAbs(p) {
		targetAbs, err = filepath.Abs(p)
		if err != nil {
			return "", err
		}
	} else {
		base, err := fs.baseDir()
		if err != nil {
			return "", err
		}
		targetAbs, err = filepath.Abs(filepath.Join(base, p))
		if err != nil {
			return "", err
		}
	}

	if fs.Unrestricted {
		return ValidateSafeReadPath(targetAbs)
	}

	roots, err := fs.roots()
	if err != nil {
		return "", err
	}

	// 安全检查：目标及其解析后的真实路径必须在任一允许根目录内
	for _, root := range roots {
		if platform.IsSubPath(root, targetAbs) {
			return ValidateSafeReadPath(targetAbs)
		}
	}
	return "", fmt.Errorf("访问被拒绝：路径超出工作区范围")
}

// validateWritePath 校验写入/修改路径安全性，除工作区边界外额外拦截系统目录与磁盘根目录。
func (fs *FileSandbox) validateWritePath(p string) (string, error) {
	abs, err := fs.validatePath(p)
	if err != nil {
		return "", err
	}
	return ValidateSafeWritePath(abs)
}

// NewFileSandbox 创建带工作目录与快照历史的沙箱（保留向后兼容）
func NewFileSandbox(workDir string) *FileSandbox {
	return &FileSandbox{WorkDir: workDir, History: NewFileHistory()}
}

// NewFileSandboxWithRoots 创建指定多个允许根目录的沙箱
func NewFileSandboxWithRoots(roots ...string) *FileSandbox {
	return &FileSandbox{AllowedRoots: roots, History: NewFileHistory()}
}
