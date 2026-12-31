package mcpsecure

import "strings"

// Scope 分级：只读默认、写 scope 二次授权。无法识别的 scope
// 按写处理（fail-closed）——宁可多问一次，不可默认放行。

var readScopeHints = []string{
	"read", "readonly", "read_only", "list", "get", "view",
	"search", "query", "fetch", "profile", "openid", "email",
	"offline_access", "inspect", "describe",
}

var writeScopeHints = []string{
	"write", "create", "update", "delete", "edit", "modify",
	"admin", "full", "manage", "send", "post", "publish",
	"upload", "execute", "run", "*",
}

// IsWriteScope 判断单个 scope 是否涉及写/管理权限。
// 先看写提示（readwrite、files:write 等含 write 即写），
// 再看只读提示；都不命中按写处理。
func IsWriteScope(scope string) bool {
	s := strings.ToLower(strings.TrimSpace(scope))
	if s == "" {
		return false
	}
	// 常见只读后缀优先于子串误判：如 "drive.readonly" 含 read 不含 write，无冲突；
	// "readwrite" 含 write，按写。
	for _, hint := range writeScopeHints {
		if strings.Contains(s, hint) {
			return true
		}
	}
	for _, hint := range readScopeHints {
		if strings.Contains(s, hint) {
			return false
		}
	}
	return true // 未知 scope fail-closed
}

// ReadOnlyScopes 过滤出只读 scope（默认授予集）。
func ReadOnlyScopes(scopes []string) []string {
	var out []string
	for _, s := range scopes {
		if strings.TrimSpace(s) != "" && !IsWriteScope(s) {
			out = append(out, s)
		}
	}
	return out
}

// WriteScopes 过滤出写 scope（需二次授权集）。
func WriteScopes(scopes []string) []string {
	var out []string
	for _, s := range scopes {
		if strings.TrimSpace(s) != "" && IsWriteScope(s) {
			out = append(out, s)
		}
	}
	return out
}

// EffectiveScopes 给定请求 scope 与写授权状态，返回实际应向
// 授权服务器请求的 scope：未二次授权时只保留只读部分。
func EffectiveScopes(requested []string, writeAuthorized bool) []string {
	if writeAuthorized {
		return append([]string(nil), requested...)
	}
	return ReadOnlyScopes(requested)
}
