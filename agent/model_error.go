package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"

	"github.com/flint-way/core/provider"
)

// ModelErrorCategory 模型调用失败的稳定分类，供上层（app/cli/web）
// 映射人话标题与建议动作。分类字符串是跨端契约，不要随意改名。
type ModelErrorCategory string

const (
	ModelErrConnection    ModelErrorCategory = "connection"     // 连不上模型服务（DNS/拒绝/重置/EOF/TLS）
	ModelErrTimeout       ModelErrorCategory = "timeout"        // 请求/流式响应超时
	ModelErrAuth          ModelErrorCategory = "auth"           // 401 API Key 无效/过期
	ModelErrForbidden     ModelErrorCategory = "forbidden"      // 403 无权访问/地区受限
	ModelErrQuota         ModelErrorCategory = "quota"          // 402 额度不足
	ModelErrNotFound      ModelErrorCategory = "not_found"      // 404 模型名或接口地址不存在
	ModelErrRateLimit     ModelErrorCategory = "rate_limit"     // 429 限流
	ModelErrServer        ModelErrorCategory = "server"         // 5xx 上游不可用
	ModelErrBadRequest    ModelErrorCategory = "bad_request"    // 400 参数/附件格式不被支持
	ModelErrEmptyResponse ModelErrorCategory = "empty_response" // 流正常结束但无内容无工具调用
	ModelErrTruncated     ModelErrorCategory = "truncated"      // 输出上限截断（finish_reason=length/max_tokens/MAX_TOKENS），正文/工具参数不完整
	ModelErrCanceled      ModelErrorCategory = "canceled"       // 用户/上下文取消
	ModelErrUnknown       ModelErrorCategory = "unknown"
)

// ModelError 是 Run/RunStream 返回的模型失败错误：带分类、状态码与
// 脱敏后的原始细节，上层不得再把分类压成一句「请稍后重试」。
// Message 是人话友好文案；Detail 是原始错误细节（已由 provider 层
// 脱敏/截断），供折叠展示排查。
type ModelError struct {
	Category   ModelErrorCategory
	StatusCode int    // HTTP 状态码，无则 0
	Code       string // 厂商错误码（如 rate_limit_error），无则空
	Message    string
	Detail     string
	Retryable  bool
	Err        error // 原始错误（errors.Is/As 穿透用）
}

func (e *ModelError) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("LLM API 错误 (HTTP %d): %s", e.StatusCode, e.Message)
	}
	return e.Message
}

func (e *ModelError) Unwrap() error { return e.Err }

// ErrorCategory 供不直接依赖本类型的上层以鸭子类型读取分类。
func (e *ModelError) ErrorCategory() string { return string(e.Category) }

// ModelStatusCode 供上层以鸭子类型读取 HTTP 状态码。
func (e *ModelError) ModelStatusCode() int { return e.StatusCode }

// Title 人话原因标题（前端错误卡标题口径，三端共用）。
func (e *ModelError) Title() string { return ModelErrorTitle(e.Category, e.StatusCode) }

// Suggestion 建议动作（前端错误卡建议口径）。
func (e *ModelError) Suggestion() string { return ModelErrorSuggestion(e.Category) }

// ModelErrorTitle 分类 -> 人话标题。
func ModelErrorTitle(cat ModelErrorCategory, statusCode int) string {
	switch cat {
	case ModelErrConnection:
		return "连不上模型服务"
	case ModelErrTimeout:
		return "模型服务响应超时"
	case ModelErrAuth:
		return "API Key 无效（401）"
	case ModelErrForbidden:
		return "无权访问该模型（403）"
	case ModelErrQuota:
		return "模型账户额度不足（402）"
	case ModelErrNotFound:
		return "模型或接口地址不存在（404）"
	case ModelErrRateLimit:
		return "请求被限流（429）"
	case ModelErrServer:
		if statusCode > 0 {
			return fmt.Sprintf("模型服务暂时不可用（%d）", statusCode)
		}
		return "模型服务暂时不可用"
	case ModelErrBadRequest:
		return "请求不被当前模型支持（400）"
	case ModelErrEmptyResponse:
		return "模型没有返回内容"
	case ModelErrTruncated:
		return "模型输出被截断"
	case ModelErrCanceled:
		return "已停止生成"
	default:
		if statusCode > 0 {
			return fmt.Sprintf("模型请求失败（HTTP %d）", statusCode)
		}
		return "模型请求失败"
	}
}

// ModelErrorSuggestion 分类 -> 建议动作。
func ModelErrorSuggestion(cat ModelErrorCategory) string {
	switch cat {
	case ModelErrConnection:
		return "检查网络与模型服务地址（BASE_URL）后重试；服务商宕机时可切换备用模型。"
	case ModelErrTimeout:
		return "稍后重试，或换一个响应更快的模型；长任务可拆小再发。"
	case ModelErrAuth:
		return "到设置里检查 API Key 是否填对、是否已过期，修正后重试。"
	case ModelErrForbidden:
		return "确认该 Key 有权访问所选模型、所在地区不受限，或切换其他模型。"
	case ModelErrQuota:
		return "充值或切换到免费/有额度的模型后重试。"
	case ModelErrNotFound:
		return "检查模型名称与接口地址（BASE_URL）是否正确，修正后重试。"
	case ModelErrRateLimit:
		return "等一会儿再重试，或切换到其他模型分担请求。"
	case ModelErrServer:
		return "上游服务暂时不可用，稍后重试；持续失败可切换备用模型。"
	case ModelErrBadRequest:
		return "调整输入或附件格式后重试，或换一个支持该输入的模型。"
	case ModelErrEmptyResponse:
		return "模型这次没有产出任何内容，直接重试原任务即可；反复出现可切换模型。"
	case ModelErrTruncated:
		return "输出达到模型单次上限被截断，已生成部分不完整；可让模型分段续写、缩短要求，或换输出上限更大的模型。"
	case ModelErrCanceled:
		return "需要时点重试即可继续原任务。"
	default:
		return "重试原任务；持续失败时展开原始错误排查，或切换模型。"
	}
}

func categoryForStatus(status int) ModelErrorCategory {
	switch {
	case status == 400:
		return ModelErrBadRequest
	case status == 401:
		return ModelErrAuth
	case status == 402:
		return ModelErrQuota
	case status == 403:
		return ModelErrForbidden
	case status == 404:
		return ModelErrNotFound
	case status == 408:
		return ModelErrTimeout
	case status == 429:
		return ModelErrRateLimit
	case status >= 500:
		return ModelErrServer
	default:
		return ModelErrUnknown
	}
}

// classifyTransportErr 把底层网络异常归类：取消/超时单列，其余连接类。
func classifyTransportErr(err error) ModelErrorCategory {
	if errors.Is(err, context.Canceled) {
		return ModelErrCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ModelErrTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ModelErrTimeout
	}
	return ModelErrConnection
}

// newModelErrorFromProvider 把 provider.APIError 转成带分类的 ModelError，
// 保留厂商错误码与原始消息（Detail），Message 用友好文案。
func newModelErrorFromProvider(pe *provider.APIError) *ModelError {
	return &ModelError{
		Category:   categoryForStatus(pe.StatusCode),
		StatusCode: pe.StatusCode,
		Code:       pe.Code,
		Message:    formatFriendlyAPIError(pe.StatusCode, pe.Message),
		Detail:     strings.TrimSpace(pe.Message),
		Retryable:  pe.Retryable,
		Err:        pe,
	}
}

// newTransportModelError 把连接/流读取异常转成带分类的 ModelError。
// Detail 保留原始错误串供折叠排查（上层展示前再脱敏 URL/密钥）。
func newTransportModelError(err error, stream bool) *ModelError {
	msg := formatFriendlyTransportError(err)
	if stream {
		msg = formatFriendlyStreamError(err)
	}
	cat := classifyTransportErr(err)
	return &ModelError{
		Category:  cat,
		Message:   msg,
		Detail:    err.Error(),
		Retryable: cat == ModelErrConnection || cat == ModelErrTimeout,
		Err:       err,
	}
}

// emptyResponseError 流正常结束（EOF/[DONE]）却没有任何文本与工具调用：
// 这是网关截断/模型空转，绝不能当成功返回空白回合。
func emptyResponseError(detail string) *ModelError {
	if strings.TrimSpace(detail) == "" {
		detail = "模型流已结束，但没有返回文本，也没有发起工具调用"
	}
	return &ModelError{
		Category:  ModelErrEmptyResponse,
		Message:   "模型没有返回内容",
		Detail:    detail,
		Retryable: true,
	}
}

// truncatedResponseError 生成被输出上限截断（finish_reason 为
// length / max_tokens / MAX_TOKENS，归一化口径见 provider）：
// 正文或工具参数是半截，绝不能当正常完成——尤其截断的工具调用
// 参数可能被误执行。Retryable=false：原样重发大概率再次截断且
// 会重复流出已展示的半截文本；换模型（failover）才有意义。
func truncatedResponseError(finishReason string, hasToolCall bool) *ModelError {
	detail := "模型输出达到单次上限被截断（finish_reason=" + finishReason + "），已生成部分不完整"
	if hasToolCall {
		detail = "模型工具调用生成到一半被输出上限截断（finish_reason=" + finishReason + "），参数不完整，未执行该工具"
	}
	return &ModelError{
		Category:  ModelErrTruncated,
		Code:      finishReason,
		Message:   "模型输出被截断",
		Detail:    detail,
		Retryable: false,
	}
}

// ClassifyModelError 把任意模型路径错误归一为 *ModelError；
// 已是 ModelError 直接返回，无法归类的返回 unknown 分类（不丢原文）。
// err 为 nil 返回 nil。
func ClassifyModelError(err error) *ModelError {
	if err == nil {
		return nil
	}
	var me *ModelError
	if errors.As(err, &me) {
		return me
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return &ModelError{
			Category:   categoryForStatus(ae.StatusCode),
			StatusCode: ae.StatusCode,
			Code:       ae.Code,
			Message:    ae.Msg,
			Detail:     strings.TrimSpace(ae.RawMsg),
			Retryable:  ae.StatusCode == 429 || ae.StatusCode >= 500,
			Err:        err,
		}
	}
	var pe *provider.APIError
	if errors.As(err, &pe) {
		return newModelErrorFromProvider(pe)
	}
	var te *transportError
	if errors.As(err, &te) {
		cat := te.Category
		if cat == "" {
			cat = classifyTransportErr(err)
		}
		return &ModelError{
			Category:  cat,
			Message:   te.Msg,
			Detail:    err.Error(),
			Retryable: cat == ModelErrConnection,
			Err:       err,
		}
	}
	if errors.Is(err, context.Canceled) {
		return &ModelError{Category: ModelErrCanceled, Message: "请求已取消", Detail: err.Error(), Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ModelError{Category: ModelErrTimeout, Message: "上游模型服务响应超时，请稍后重试", Detail: err.Error(), Err: err}
	}
	var urlErr *url.Error
	var netOpErr *net.OpError
	if errors.As(err, &urlErr) || errors.As(err, &netOpErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return newTransportModelError(err, false)
	}
	// 重试/熔断包装层（fmt.Errorf %w）里的分类已在上面穿透命中；
	// 走到这里的是真未知错误：保留原文，不压成「请稍后重试」。
	return &ModelError{
		Category: ModelErrUnknown,
		Message:  err.Error(),
		Detail:   err.Error(),
		Err:      err,
	}
}

// asModelError 供 loop 出口使用：保证 Run/RunStream 的模型失败
// 一律以 *ModelError 返回（errors.As 可取分类）。
func asModelError(err error) error {
	if err == nil {
		return nil
	}
	return ClassifyModelError(err)
}
