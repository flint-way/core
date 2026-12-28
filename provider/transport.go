package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// 本文件是三家厂商适配器共享的传输层原语：JSON POST、SSE 帧解析、
// 流式事件队列与错误脱敏。厂商协议细节（请求体形状、事件语义、
// 鉴权头、错误体结构）全部留在各自的适配器文件里；新加一家厂商
// 只需新加一个适配器文件，复用这里的原语，不重复写 HTTP/SSE。
//
// 这里刻意不做重试：重试/熔断/跨厂商 failover 由上层按 APIError 的
// Retryable/Failover 分类统一决策（见 classifyHTTPStatus）。传输层
// 内部重试会放大延迟、掩盖 failover 时机，流式场景还有重复计费风险。

// postJSON 把 payload 序列化为 JSON 并 POST 到 url，返回原始响应。
// 状态码判定与错误体解析是厂商语义，留给适配器；调用方负责关闭 Body。
func postJSON(ctx context.Context, client *http.Client, url string, header http.Header, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vs := range header {
		req.Header[k] = append([]string(nil), vs...)
	}
	return client.Do(req)
}

// readErrorBody 读取并关闭错误响应体（上限 16KB，防止网关返回超大
// HTML 错误页时把内存与日志撑爆）。
func readErrorBody(resp *http.Response) []byte {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	return raw
}

// sanitizeErrorMessage 对厂商错误消息脱敏后返回：抹掉可能被服务端
// 回显的密钥，并截断超长内容。错误消息会进入日志与上层友好文案，
// 不能把 API Key 或整页 HTML 带出去。
func sanitizeErrorMessage(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}
	msg = strings.TrimSpace(msg)
	const maxRunes = 512
	if r := []rune(msg); len(r) > maxRunes {
		msg = string(r[:maxRunes]) + "…"
	}
	return msg
}

// sseEvent 是一帧 Server-Sent Events：event 名与拼接后的 data 原文。
type sseEvent struct {
	Name string
	Data []byte
}

// sseReader 按 SSE 规范逐帧读取：空行分帧、多行 data 以 \n 拼接、
// ":" 开头为注释行（心跳）、字段值去掉冒号后至多一个空格。
// 三家流式接口（Anthropic/OpenAI/Gemini）都是这一形状。
type sseReader struct {
	scanner *bufio.Scanner
}

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	// 单帧可能携带大段 tool 参数或 thinking，行缓冲上限放宽到 8MB。
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return &sseReader{scanner: sc}
}

// Next 返回下一帧；流正常结束返回 io.EOF。最后一帧即使没有以空行
// 结尾也会被交付（部分网关关流前不补空行）。
func (r *sseReader) Next() (sseEvent, error) {
	var ev sseEvent
	var dataLines []string
	hasFrame := false
	for r.scanner.Scan() {
		line := strings.TrimSuffix(r.scanner.Text(), "\r")
		if line == "" {
			if hasFrame {
				ev.Data = []byte(strings.Join(dataLines, "\n"))
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		name, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch name {
		case "event":
			ev.Name = strings.TrimSpace(value)
			hasFrame = true
		case "data":
			dataLines = append(dataLines, value)
			hasFrame = true
		}
		// id/retry 等字段与模型流无关，忽略。
	}
	if err := r.scanner.Err(); err != nil {
		return sseEvent{}, err
	}
	if hasFrame {
		ev.Data = []byte(strings.Join(dataLines, "\n"))
		return ev, nil
	}
	return sseEvent{}, io.EOF
}

// queuedStream 是三家共用的 Stream 骨架：适配器提供 pull 回调，
// 每次调用解码一帧厂商事件并返回零到多个统一 StreamEvent；
// 返回 io.EOF 表示流正常结束。骨架负责事件排队与统一的结束语义：
// 先发 EventDone，下一次 Next 返回 io.EOF。
type queuedStream struct {
	body       io.ReadCloser
	pull       func() ([]*StreamEvent, error)
	pending    []*StreamEvent
	pendingErr error // 事件交付完后要返回的错误（与事件同帧到达时）
	done       bool  // 已发 EventDone 或已出错，下一次 Next 返回 io.EOF
}

func newQueuedStream(body io.ReadCloser, pull func() ([]*StreamEvent, error)) *queuedStream {
	return &queuedStream{body: body, pull: pull}
}

func (s *queuedStream) Close() error {
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (s *queuedStream) Next() (*StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.pendingErr != nil {
			err := s.pendingErr
			s.pendingErr = nil
			return nil, err
		}
		if s.done {
			return nil, io.EOF
		}
		events, err := s.pull()
		s.pending = append(s.pending, events...)
		switch {
		case err == nil:
			// 本帧无统一事件（如 ping）时继续拉下一帧。
		case errors.Is(err, io.EOF):
			s.done = true
			s.pending = append(s.pending, &StreamEvent{Type: EventDone})
		default:
			// 出错后不再拉取；同帧事件先交付，错误随后返回（不发 EventDone）。
			s.done = true
			s.pendingErr = err
		}
	}
}

// mergeUsageSnapshot 把一帧 Usage 快照按字段取最大值并入累积值。
// 三家的流式 Usage 都是累计口径但字段到齐时机不同（如 Anthropic
// message_start 只带 input/cache、message_delta 只带 output），
// 取最大值合并后逐帧发出快照，下游取最后一个事件即可拿到完整值。
// TotalTokens 的口径因厂商而异，由适配器在合并后自行校正。
func mergeUsageSnapshot(dst *Usage, src Usage) {
	dst.PromptTokens = max(dst.PromptTokens, src.PromptTokens)
	dst.CompletionTokens = max(dst.CompletionTokens, src.CompletionTokens)
	dst.TotalTokens = max(dst.TotalTokens, src.TotalTokens)
	dst.CachedTokens = max(dst.CachedTokens, src.CachedTokens)
	dst.CacheCreationTokens = max(dst.CacheCreationTokens, src.CacheCreationTokens)
}
