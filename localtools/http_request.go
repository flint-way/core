package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HttpRequest 支持完整 HTTP 方法（GET/POST/PUT/PATCH/DELETE/HEAD/OPTIONS）、自定义请求头与请求体。
type HttpRequest struct {
	AllowPrivateNetwork bool
}

type HttpRequestArgs struct {
	Method     string            `json:"method,omitempty"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	CleanHTML  bool              `json:"clean_html,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
}

func (h *HttpRequest) Execute(ctx context.Context, argument string) (string, error) {
	var args HttpRequestArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	rawURL := strings.TrimSpace(args.URL)
	if rawURL == "" {
		return "", fmt.Errorf("url 不能为空")
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", fmt.Errorf("无效的 URL 格式")
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return "", fmt.Errorf("只支持 http/https 协议")
	}

	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
	default:
		return "", fmt.Errorf("不支持的 HTTP 方法: %s", method)
	}

	timeout := 15 * time.Second
	if args.TimeoutSec > 0 {
		if args.TimeoutSec > 60 {
			args.TimeoutSec = 60
		}
		timeout = time.Duration(args.TimeoutSec) * time.Second
	}

	var bodyReader io.Reader
	if args.Body != "" {
		bodyReader = strings.NewReader(args.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return "", fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "Flintway/1.0 (+https://github.com/flint-way/flintway)")
	for k, v := range args.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}

	client := &http.Client{Timeout: timeout, Transport: ssrfGuardTransport(h.AllowPrivateNetwork)}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("读取响应失败: %w", err)
	}

	content := string(respBytes)
	if args.CleanHTML {
		content = cleanHTML(content)
	}
	const maxLen = 8000
	if len(content) > maxLen {
		content = content[:maxLen] + fmt.Sprintf("\n... [内容过长，已截断至 %d 字符]", maxLen)
	}

	ct := resp.Header.Get("Content-Type")
	return fmt.Sprintf("方法: %s\n来源: %s\n状态码: %d %s\nContent-Type: %s\n内容:\n%s",
		method, rawURL, resp.StatusCode, resp.Status, ct, content), nil
}

func (h *HttpRequest) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryNetwork, SideEffect: true}
}

func (h *HttpRequest) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "http_request",
		Description: "发起通用 HTTP 请求（支持 GET/POST/PUT/PATCH/DELETE/HEAD/OPTIONS），可设置请求头与请求体，返回状态码、Content-Type 与响应正文（适用于 REST API 调试与接口调用）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"method": map[string]any{
					"type":        "string",
					"description": "HTTP 方法：GET/POST/PUT/PATCH/DELETE/HEAD/OPTIONS，默认 GET",
				},
				"url": map[string]any{
					"type":        "string",
					"description": "完整的 HTTP/HTTPS URL",
				},
				"headers": map[string]any{
					"type":        "object",
					"description": "可选：自定义请求头键值对",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "可选：请求体字符串（如 JSON）",
				},
				"clean_html": map[string]any{
					"type":        "boolean",
					"description": "是否清洗 HTML 标签，默认 false",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"description": "请求超时秒数（1-60），默认 15",
				},
			},
			"required": []string{"url"},
		},
	}
}
