package mcpsecure

import (
	"fmt"
	"strings"
)

// TokenError 是 token 失效类错误的人话翻译：Code 给程序分支，
// Message/Hint 直接进错误卡，绝不把 invalid_grant 之类原始
// 报错甩给普通用户。Cause 保留原始错误供折叠日志。
type TokenError struct {
	Code    string // token_expired | token_revoked | token_forbidden | token_invalid
	Message string
	Hint    string
	Cause   error
}

func (e *TokenError) Error() string {
	if e.Hint != "" {
		return e.Message + "。" + e.Hint
	}
	return e.Message
}

func (e *TokenError) Unwrap() error { return e.Cause }

// ClassifyTokenError 把 HTTP 状态码 / OAuth 错误串翻译成人话。
// 不是 token 类问题返回 nil，调用方走自己的错误路径。
// connectorName 用于文案（如「Notion」），可为空。
func ClassifyTokenError(statusCode int, err error, connectorName string) *TokenError {
	name := strings.TrimSpace(connectorName)
	if name == "" {
		name = "该远程服务"
	}
	raw := ""
	if err != nil {
		raw = strings.ToLower(err.Error())
	}
	reauth := fmt.Sprintf("请在连接器设置里重新授权「%s」，授权完成后再重连", name)
	switch {
	case strings.Contains(raw, "invalid_grant") ||
		strings.Contains(raw, "refresh token") && (strings.Contains(raw, "expired") || strings.Contains(raw, "revoked") || strings.Contains(raw, "invalid")):
		return &TokenError{
			Code:    "token_expired",
			Message: fmt.Sprintf("「%s」的授权已过期或已被撤销", name),
			Hint:    reauth,
			Cause:   err,
		}
	case strings.Contains(raw, "token_expired") || strings.Contains(raw, "expired_token") ||
		strings.Contains(raw, "token has expired") || strings.Contains(raw, "access token expired"):
		return &TokenError{
			Code:    "token_expired",
			Message: fmt.Sprintf("「%s」的授权已过期", name),
			Hint:    reauth,
			Cause:   err,
		}
	case strings.Contains(raw, "revoked") || strings.Contains(raw, "invalid_token"):
		return &TokenError{
			Code:    "token_revoked",
			Message: fmt.Sprintf("「%s」的授权已被撤销或失效", name),
			Hint:    reauth + "；若不是你主动撤销的，请检查该服务账号的安全设置",
			Cause:   err,
		}
	case statusCode == 401 || strings.Contains(raw, "401") && strings.Contains(raw, "unauthorized") ||
		strings.Contains(raw, "unauthorized"):
		return &TokenError{
			Code:    "token_invalid",
			Message: fmt.Sprintf("「%s」拒绝了当前授权（未授权）", name),
			Hint:    reauth,
			Cause:   err,
		}
	case statusCode == 403 || strings.Contains(raw, "insufficient_scope") ||
		strings.Contains(raw, "insufficient scope"):
		return &TokenError{
			Code:    "token_forbidden",
			Message: fmt.Sprintf("「%s」的当前授权权限不足", name),
			Hint:    "该操作可能需要写权限：请确认后单独授权写权限并重新授权，或换用权限足够的账号",
			Cause:   err,
		}
	}
	return nil
}
