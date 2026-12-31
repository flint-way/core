//go:build windows

package mcpsecure

import (
	"encoding/base64"
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// Windows：DPAPI（当前用户密钥）加密后存文件。密文只能由同一
// Windows 用户解密，等同进系统凭证保护；加密失败绝不回退明文。

const dpapiPrefix = "dpapi:"

type dataBlob struct {
	cbData uint32
	pbData *byte
}

var (
	crypt32                = syscall.NewLazyDLL("crypt32.dll")
	procCryptProtectData   = crypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32.NewProc("CryptUnprotectData")
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree          = kernel32.NewProc("LocalFree")
)

type dpapiProtector struct{}

func (dpapiProtector) backend() string { return "windows-dpapi" }
func (dpapiProtector) degraded() bool  { return false }
func (dpapiProtector) note() string {
	return "凭证经 Windows DPAPI（当前用户密钥）加密存储"
}

func (dpapiProtector) protect(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	raw := []byte(plain)
	in := dataBlob{cbData: uint32(len(raw)), pbData: &raw[0]}
	var out dataBlob
	r1, _, callErr := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0,
		0x01, // CRYPTPROTECT_UI_FORBIDDEN
		uintptr(unsafe.Pointer(&out)),
	)
	if r1 == 0 || out.pbData == nil {
		return "", fmt.Errorf("mcpsecure: DPAPI 加密失败: %v", callErr)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	enc := unsafe.Slice(out.pbData, out.cbData)
	return dpapiPrefix + base64.StdEncoding.EncodeToString(enc), nil
}

func (dpapiProtector) unprotect(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, dpapiPrefix) {
		// 非 DPAPI 密文（旧明文迁移残留）：拒绝当明文用，防静默降级。
		return "", fmt.Errorf("mcpsecure: 凭证不是 DPAPI 密文，拒绝读取")
	}
	cipherBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, dpapiPrefix))
	if err != nil || len(cipherBytes) == 0 {
		return "", fmt.Errorf("mcpsecure: DPAPI 密文损坏")
	}
	in := dataBlob{cbData: uint32(len(cipherBytes)), pbData: &cipherBytes[0]}
	var out dataBlob
	r1, _, callErr := procCryptUnprotectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0,
		0x01,
		uintptr(unsafe.Pointer(&out)),
	)
	if r1 == 0 || out.pbData == nil {
		return "", fmt.Errorf("mcpsecure: DPAPI 解密失败（换了 Windows 用户或密文损坏）: %v", callErr)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return string(unsafe.Slice(out.pbData, out.cbData)), nil
}

// NewSecretStore Windows 实现：DPAPI 加密文件（dir 为配置目录）。
func NewSecretStore(dir string, _ SecretOptions) (SecretStore, error) {
	return newFileSecretStore(dir, dpapiProtector{}, false), nil
}
