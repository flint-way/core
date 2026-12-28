package mcp

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
)

// HTTPConfig 配置 MCP Streamable HTTP (SSE) 远程客户端。
type HTTPConfig struct {
	Endpoint        string            `json:"endpoint"`
	BearerToken     string            `json:"bearer_token,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	ProtocolVersion string            `json:"protocol_version,omitempty"`
	HTTPClient      *http.Client      `json:"-"`
}

// NewHTTPClient 连接并初始化远程 MCP Streamable HTTP (SSE) 服务端。
// 传输层使用 mark3labs/mcp-go 的 Streamable HTTP client（响应可为
// JSON 或 SSE 流）；会话过期（404）时自动重新 initialize 并重试一次，
// 与旧手写实现行为一致。Close 时由传输层发送 DELETE 终止会话。
func NewHTTPClient(ctx context.Context, cfg HTTPConfig) (Client, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, fmt.Errorf("mcp: empty HTTP endpoint")
	}

	headers := make(map[string]string, len(cfg.Headers)+1)
	for k, v := range cfg.Headers {
		headers[k] = v
	}
	if cfg.BearerToken != "" {
		headers["Authorization"] = "Bearer " + cfg.BearerToken
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}

	// buildConn 构造传输连接并完成 initialize 握手；初次连接与
	// 会话过期重连共用。重连须新建 client：旧传输在 404 后已
	// 标记会话结束，无法在原连接上重新 initialize。
	buildConn := func(ctx context.Context) (*client.Client, ServerInfo, error) {
		conn, err := client.NewStreamableHttpClient(ep,
			transport.WithHTTPHeaders(headers),
			transport.WithHTTPBasicClient(httpClient),
		)
		if err != nil {
			return nil, ServerInfo{}, fmt.Errorf("mcp: http initialize: %w", err)
		}
		if err := conn.Start(ctx); err != nil {
			_ = conn.Close()
			return nil, ServerInfo{}, fmt.Errorf("mcp: http initialize: %w", err)
		}
		info, err := initializeConn(ctx, conn, cfg.ProtocolVersion, "mcp: http initialize")
		if err != nil {
			_ = conn.Close()
			return nil, ServerInfo{}, err
		}
		return conn, info, nil
	}

	conn, info, err := buildConn(ctx)
	if err != nil {
		return nil, err
	}
	c := &baseClient{
		conn:       conn,
		serverInfo: info,
		reconnect:  buildConn,
	}
	if _, err := c.RefreshTools(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}
