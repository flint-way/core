//go:build !windows && !darwin

package mcpsecure

// Linux 等平台：无统一系统钥匙串（libsecret 依赖桌面环境，
// 无头环境不可用），显式降级为明文 0600 文件。降级必须被
// 调用方显式允许（SecretOptions.AllowDegraded）且 UI 明示
// Note 文案，绝不静默明文落盘。

type plaintextProtector struct{}

func (plaintextProtector) backend() string { return "plaintext-file-0600-degraded" }
func (plaintextProtector) degraded() bool  { return true }
func (plaintextProtector) note() string {
	return "本平台未接系统钥匙串：凭证以明文存本地文件（权限 0600，仅当前用户可读，同用户进程可读）"
}
func (plaintextProtector) protect(plain string) (string, error)   { return plain, nil }
func (plaintextProtector) unprotect(stored string) (string, error) { return stored, nil }

// NewSecretStore 降级实现：明文 0600 文件，写入需显式允许降级。
func NewSecretStore(dir string, opts SecretOptions) (SecretStore, error) {
	return newFileSecretStore(dir, plaintextProtector{}, opts.AllowDegraded), nil
}
