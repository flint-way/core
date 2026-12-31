package mcpsecure

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// SecretStore 是 MCP 凭证（OAuth token / 静态 token）的存储抽象。
// 平台实现：Windows DPAPI 加密文件、macOS 系统钥匙串（Keychain）、
// Linux 显式降级（明文 0600 文件，必须调用方显式允许才写入，
// 绝不静默降级）。account 是连接器维度的键，如 "oauth:<id>"。
type SecretStore interface {
	Set(account, secret string) error
	Get(account string) (string, error) // 不存在返回 ErrSecretNotFound
	Delete(account string) error
	Backend() string  // windows-dpapi | macos-keychain | plaintext-file-0600-degraded
	Degraded() bool   // true 表示未进系统钥匙串，UI 必须明示
	Note() string     // 给 UI 的存储方式人话说明
}

var (
	ErrSecretNotFound = errors.New("mcpsecure: secret not found")
	// ErrDegradedStorage 降级存储未被显式允许时的写入拒绝。
	ErrDegradedStorage = errors.New("mcpsecure: 本平台无系统钥匙串，降级明文存储未被显式允许")
)

// SecretOptions 控制降级行为。
type SecretOptions struct {
	// AllowDegraded 显式允许 Linux 等无钥匙串平台明文 0600 存储。
	// 调用方只有在已向用户明示（Note 文案）后才应置 true。
	AllowDegraded bool
}

// protector 是文件型后端的加解密钩子（DPAPI / 明文降级）。
type protector interface {
	protect(plain string) (string, error)
	unprotect(stored string) (string, error)
	backend() string
	degraded() bool
	note() string
}

// fileSecretStore 把全部 secret 存一个 JSON 文件（0600、原子替换），
// 值经 protector 处理。Windows=DPAPI 密文，Linux=明文（降级）。
type fileSecretStore struct {
	mu            sync.Mutex
	path          string
	prot          protector
	allowDegraded bool
}

func newFileSecretStore(dir string, prot protector, allowDegraded bool) *fileSecretStore {
	return &fileSecretStore{
		path:          filepath.Join(dir, "mcp_secrets.json"),
		prot:          prot,
		allowDegraded: allowDegraded,
	}
}

func (s *fileSecretStore) Backend() string { return s.prot.backend() }
func (s *fileSecretStore) Degraded() bool  { return s.prot.degraded() }
func (s *fileSecretStore) Note() string    { return s.prot.note() }

func (s *fileSecretStore) loadLocked() (map[string]string, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	doc := map[string]string{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("mcpsecure: 凭证文件损坏: %w", err)
	}
	return doc, nil
}

func (s *fileSecretStore) saveLocked(doc map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	// WriteFile 对已存在 tmp 不收紧权限，显式 chmod 后再 rename。
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, s.path)
}

func (s *fileSecretStore) Set(account, secret string) error {
	if strings.TrimSpace(account) == "" {
		return fmt.Errorf("mcpsecure: account 为空")
	}
	if s.prot.degraded() && !s.allowDegraded {
		return ErrDegradedStorage
	}
	stored, err := s.prot.protect(secret)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	doc[account] = stored
	return s.saveLocked(doc)
}

func (s *fileSecretStore) Get(account string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return "", err
	}
	stored, ok := doc[account]
	if !ok {
		return "", ErrSecretNotFound
	}
	return s.prot.unprotect(stored)
}

func (s *fileSecretStore) Delete(account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	if _, ok := doc[account]; !ok {
		return nil
	}
	delete(doc, account)
	return s.saveLocked(doc)
}

// Accounts 列出已存 account（不含值），供迁移/清理用。
func (s *fileSecretStore) Accounts() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(doc))
	for k := range doc {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}
