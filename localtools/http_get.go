package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type HttpClient struct {
	AllowPrivateNetwork bool
}

type HttpGetArgs struct {
	URL string `json:"url"`
}

func (h *HttpClient) Execute(ctx context.Context, argument string) (string, error) {
	var args HttpGetArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.URL == "" {
		return "", fmt.Errorf("url 不能为空")
	}

	// 校验 URL 格式
	parsedURL, err := url.Parse(args.URL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", fmt.Errorf("无效的 URL 格式")
	}
	// 只允许 HTTP/HTTPS
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return "", fmt.Errorf("只支持 http/https 协议")
	}

	client := &http.Client{Timeout: 15 * time.Second, Transport: ssrfGuardTransport(h.AllowPrivateNetwork)}
	req, err := http.NewRequestWithContext(ctx, "GET", args.URL, nil)
	if err != nil {
		return "", fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "Flintway/1.0 (+https://github.com/flint-way/flintway)")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取响应失败: %w", err)
	}

	content := string(body)
	// 简单清洗：去除 script/style 标签，多余空白
	content = cleanHTML(content)

	// 限制返回长度
	const maxLen = 5000
	if len(content) > maxLen {
		content = content[:maxLen] + "\n... [内容过长，已截断至 " + fmt.Sprintf("%d", maxLen) + " 字符]"
	}

	return fmt.Sprintf("来源: %s\n状态码: %d\n内容:\n%s", args.URL, resp.StatusCode, content), nil
}

// cleanHTML 简单清洗 HTML，提取文本内容
func cleanHTML(html string) string {
	// 去除 script 标签及内容
	reScript := regexp.MustCompile(`(?s)<script[^>]*>.*?</script>`)
	html = reScript.ReplaceAllString(html, "")

	// 去除 style 标签及内容
	reStyle := regexp.MustCompile(`(?s)<style[^>]*>.*?</style>`)
	html = reStyle.ReplaceAllString(html, "")

	// 去除 HTML 注释
	reComment := regexp.MustCompile(`(?s)<!--.*?-->`)
	html = reComment.ReplaceAllString(html, "")

	// 替换 <br>, <p>, <div> 等为换行
	reBlock := regexp.MustCompile(`(?i)</?(p|div|br|h[1-6]|li|tr|td|th)[^>]*>`)
	html = reBlock.ReplaceAllString(html, "\n")

	// 去除其余标签
	reTags := regexp.MustCompile(`(?s)<[^>]+>`)
	html = reTags.ReplaceAllString(html, "")

	// 解码常见 HTML 实体
	html = strings.ReplaceAll(html, "&nbsp;", " ")
	html = strings.ReplaceAll(html, "&lt;", "<")
	html = strings.ReplaceAll(html, "&gt;", ">")
	html = strings.ReplaceAll(html, "&amp;", "&")
	html = strings.ReplaceAll(html, "&quot;", "\"")
	html = strings.ReplaceAll(html, "&#39;", "'")

	// 压缩多余空白
	reSpace := regexp.MustCompile(`\s+`)
	html = reSpace.ReplaceAllString(html, " ")

	return strings.TrimSpace(html)
}

func (h *HttpClient) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}

func (h *HttpClient) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "http_get",
		Description: "发起 HTTP GET 请求获取网页内容。可用于搜索引擎、API 接口、网页抓取。返回清洗后的文本内容（去除脚本、样式、标签），最长 5000 字符。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{
					"type":        "string",
					"description": "完整的 HTTP/HTTPS URL，如 https://api.github.com/users/octocat",
				},
			},
			"required": []string{"url"},
		},
	}
}
