package recipe

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// appendSink 实现内置 append_file：无人值守唯一允许的写。
// 约束全部在此收口：目标必须落在宿主目录内、路径静态绑定
// （校验层保证）、只追加不截断、拒绝符号链接目标。
type appendSink struct {
	mu  sync.Mutex
	dir string
}

const maxAppendBytes = 1 << 20

func (s *appendSink) append(boundPath, content string) (string, error) {
	if len(content) > maxAppendBytes {
		return "", fmt.Errorf("append_file 内容超过 %d 字节上限", maxAppendBytes)
	}
	target, err := s.resolve(boundPath)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("append_file 目标是符号链接，拒绝写入: %s", boundPath)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", fmt.Errorf("append_file 创建目录失败: %w", err)
	}
	// MkdirAll 后再查一遍父目录链，防中途被换成指向外部的链接。
	if err := s.checkNoSymlinkEscape(target); err != nil {
		return "", err
	}
	f, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("append_file 打开失败: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return "", fmt.Errorf("append_file 写入失败: %w", err)
	}
	return fmt.Sprintf("appended %d bytes to %s", len(content), boundPath), nil
}

// resolve 把 bound 路径解析到宿主目录内，越界（../、绝对路径
// 指向外部）直接拒绝。
func (s *appendSink) resolve(boundPath string) (string, error) {
	root, err := filepath.Abs(s.dir)
	if err != nil {
		return "", err
	}
	target := boundPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	target = filepath.Clean(target)
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("append_file 路径越出宿主落盘目录: %s", boundPath)
	}
	if rel == "." {
		return "", fmt.Errorf("append_file 路径不能是目录本身")
	}
	return target, nil
}

func (s *appendSink) checkNoSymlinkEscape(target string) error {
	root, err := filepath.Abs(s.dir)
	if err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil // 根目录尚不存在时 MkdirAll 已建，异常则不阻断
	}
	realParent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return nil
	}
	rel, err := filepath.Rel(realRoot, realParent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("append_file 父目录经符号链接越出宿主落盘目录")
	}
	return nil
}
