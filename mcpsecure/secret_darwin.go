//go:build darwin

package mcpsecure

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// macOS：系统钥匙串（Keychain），经 /usr/bin/security 存取
// generic password，service 固定 flintway-mcp、account 为连接器键。
// 密码经 stdin 交互模式（security -i）传入，不进 argv（ps 可见）。
// 首次访问钥匙串时系统可能弹窗请用户允许，属预期行为。

const keychainService = "flintway-mcp"

type keychainStore struct {
	// run 可注入测试替身；nil 用真实 security 命令。
	run func(stdin string, args ...string) (string, error)
}

func (s *keychainStore) Backend() string { return "macos-keychain" }
func (s *keychainStore) Degraded() bool  { return false }
func (s *keychainStore) Note() string {
	return "凭证存 macOS 系统钥匙串（Keychain）"
}

func (s *keychainStore) execSecurity(stdin string, args ...string) (string, error) {
	if s.run != nil {
		return s.run(stdin, args...)
	}
	cmd := exec.Command("/usr/bin/security", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("security %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}

// quoteSecurityArg 给 security -i 交互命令做双引号转义。
func quoteSecurityArg(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", "")
	return `"` + v + `"`
}

func (s *keychainStore) Set(account, secret string) error {
	if strings.TrimSpace(account) == "" {
		return fmt.Errorf("mcpsecure: account 为空")
	}
	// -U 更新已存在项；整条命令走 stdin，secret 不出现在 argv。
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n",
		quoteSecurityArg(keychainService), quoteSecurityArg(account), quoteSecurityArg(secret))
	_, err := s.execSecurity(line, "-i")
	if err != nil {
		return fmt.Errorf("mcpsecure: 写入钥匙串失败: %w", err)
	}
	return nil
}

func (s *keychainStore) Get(account string) (string, error) {
	out, err := s.execSecurity("", "find-generic-password",
		"-s", keychainService, "-a", account, "-w")
	if err != nil {
		if strings.Contains(err.Error(), "could not be found") ||
			strings.Contains(err.Error(), "SecKeychainSearchCopyNext") {
			return "", ErrSecretNotFound
		}
		return "", fmt.Errorf("mcpsecure: 读取钥匙串失败: %w", err)
	}
	return strings.TrimRight(out, "\n"), nil
}

func (s *keychainStore) Delete(account string) error {
	_, err := s.execSecurity("", "delete-generic-password",
		"-s", keychainService, "-a", account)
	if err != nil && (strings.Contains(err.Error(), "could not be found") ||
		strings.Contains(err.Error(), "SecKeychainSearchCopyNext")) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("mcpsecure: 删除钥匙串条目失败: %w", err)
	}
	return nil
}

// NewSecretStore macOS 实现：系统钥匙串（dir 不使用）。
func NewSecretStore(_ string, _ SecretOptions) (SecretStore, error) {
	return &keychainStore{}, nil
}
