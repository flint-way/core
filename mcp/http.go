package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HTTPConfig 配置 MCP Streamable HTTP (SSE) 远程客户端。
type HTTPConfig struct {
	Endpoint        string            `json:"endpoint"`
	BearerToken     string            `json:"bearer_token,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	ProtocolVersion string            `json:"protocol_version,omitempty"`
	HTTPClient      *http.Client      `json:"-"`
}

type httpClient struct {
	endpoint   string
	bearer     string
	headers    map[string]string
	proto      string
	client     *http.Client
	reqSeq     atomic.Int64
	mu         sync.RWMutex
	sessionID  string
	serverInfo ServerInfo
	tools      []ToolSpec
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

var errSessionExpired = errors.New("mcp: session expired (404)")

// NewHTTPClient 连接并初始化远程 MCP Streamable HTTP (SSE) 服务端。
func NewHTTPClient(ctx context.Context, cfg HTTPConfig) (Client, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, fmt.Errorf("mcp: empty HTTP endpoint")
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 60 * time.Second}
	}
	proto := strings.TrimSpace(cfg.ProtocolVersion)
	if proto == "" {
		proto = DefaultProtocolVersion
	}

	c := &httpClient{
		endpoint: ep,
		bearer:   cfg.BearerToken,
		headers:  cfg.Headers,
		proto:    proto,
		client:   cli,
	}
	if err := c.initialize(ctx); err != nil {
		return nil, err
	}
	if _, err := c.RefreshTools(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *httpClient) initialize(ctx context.Context) error {
	c.mu.Lock()
	c.sessionID = ""
	c.mu.Unlock()

	raw, err := c.roundTrip(ctx, "initialize", map[string]any{
		"protocolVersion": c.proto,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    defaultClientName,
			"version": defaultClientVersion,
		},
	}, true)
	if err != nil {
		return fmt.Errorf("mcp: http initialize: %w", err)
	}
	var initRes struct {
		ServerInfo ServerInfo `json:"serverInfo"`
	}
	_ = json.Unmarshal(raw, &initRes)
	c.mu.Lock()
	c.serverInfo = initRes.ServerInfo
	c.mu.Unlock()

	// 发送 notifications/initialized（无 id，不强制要求响应体）
	_, _ = c.roundTrip(ctx, "notifications/initialized", map[string]any{}, false)
	return nil
}

func (c *httpClient) ServerInfo() ServerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

func (c *httpClient) Tools() []ToolSpec {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]ToolSpec(nil), c.tools...)
}

func (c *httpClient) RefreshTools(ctx context.Context) ([]ToolSpec, error) {
	raw, err := c.callWithReconnect(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("mcp: tools/list: %w", err)
	}
	var listRes struct {
		Tools []ToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listRes); err != nil {
		return nil, fmt.Errorf("mcp: decode tools/list: %w", err)
	}
	c.mu.Lock()
	c.tools = listRes.Tools
	c.mu.Unlock()
	return append([]ToolSpec(nil), listRes.Tools...), nil
}

func (c *httpClient) Call(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("mcp: tool name is empty")
	}
	raw, err := c.callWithReconnect(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": arguments,
	})
	if err != nil {
		return "", fmt.Errorf("mcp: call tool %s: %w", name, err)
	}
	var callRes struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &callRes); err != nil {
		return "", fmt.Errorf("mcp: decode tool result: %w", err)
	}
	var parts []string
	for _, item := range callRes.Content {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	out := strings.Join(parts, "\n")
	if callRes.IsError {
		return "", fmt.Errorf("mcp: tool %s error: %s", name, out)
	}
	return out, nil
}

func (c *httpClient) Close() error {
	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	if sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint, nil)
	if err != nil {
		return nil
	}
	c.applyHeaders(req, sid)
	resp, err := c.client.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
	return nil
}

func (c *httpClient) callWithReconnect(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, err := c.roundTrip(ctx, method, params, true)
	if errors.Is(err, errSessionExpired) {
		if initErr := c.initialize(ctx); initErr != nil {
			return nil, initErr
		}
		return c.roundTrip(ctx, method, params, true)
	}
	return raw, err
}

func (c *httpClient) applyHeaders(req *http.Request, sessionID string) {
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
}

func (c *httpClient) roundTrip(ctx context.Context, method string, params any, wantReply bool) (json.RawMessage, error) {
	payload := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if wantReply {
		payload.ID = c.reqSeq.Add(1)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	c.applyHeaders(req, sid)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, errSessionExpired
	}
	if resp.StatusCode == http.StatusAccepted && !wantReply {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if !wantReply {
		return nil, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return readRPCFromSSE(resp.Body, payload.ID)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("empty JSON-RPC response")
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, err
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("rpc %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

func readRPCFromSSE(r io.Reader, expectedID int64) (json.RawMessage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string

	flush := func() (json.RawMessage, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		joined := strings.Join(dataLines, "\n")
		dataLines = nil
		var rpcResp rpcResponse
		if err := json.Unmarshal([]byte(joined), &rpcResp); err != nil {
			return nil, false, nil
		}
		if expectedID != 0 && rpcResp.ID != expectedID {
			return nil, false, nil
		}
		if rpcResp.Error != nil {
			return nil, true, fmt.Errorf("rpc %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
		}
		return rpcResp.Result, true, nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if res, matched, err := flush(); matched || err != nil {
				return res, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if res, matched, err := flush(); matched || err != nil {
		return res, err
	}
	return nil, fmt.Errorf("sse stream ended without matching JSON-RPC response")
}
