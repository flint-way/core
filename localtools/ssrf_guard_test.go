package localtools

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestIsPublicIP 表驱动：非公网段一律 false，公网段一律 true
func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
		why  string
	}{
		{"127.0.0.1", false, "IPv4 环回"},
		{"127.255.255.254", false, "IPv4 环回末位"},
		{"::1", false, "IPv6 环回"},
		{"10.1.2.3", false, "私网 10/8"},
		{"172.16.0.1", false, "私网 172.16/12 起点"},
		{"172.31.255.254", false, "私网 172.16/12 末位"},
		{"192.168.1.1", false, "私网 192.168/16"},
		{"169.254.169.254", false, "链路本地 / 云元数据"},
		{"fe80::1", false, "IPv6 链路本地"},
		{"fc00::1", false, "IPv6 唯一本地 fc00::/7"},
		{"fd12:3456:789a::1", false, "IPv6 唯一本地 fd00::/8"},
		{"0.0.0.0", false, "未指定"},
		{"::", false, "IPv6 未指定"},
		{"224.0.0.1", false, "多播"},
		{"ff02::1", false, "IPv6 多播"},
		{"255.255.255.255", false, "广播（240/4 内）"},
		{"100.64.0.1", false, "CGNAT 100.64/10"},
		{"100.127.255.254", false, "CGNAT 末位"},
		{"192.0.2.1", false, "TEST-NET-1"},
		{"198.51.100.1", false, "TEST-NET-2"},
		{"203.0.113.1", false, "TEST-NET-3"},
		{"240.0.0.1", false, "保留 240/4"},
		{"::ffff:127.0.0.1", false, "IPv4-mapped 环回"},
		{"::ffff:10.0.0.1", false, "IPv4-mapped 私网"},
		{"::ffff:169.254.169.254", false, "IPv4-mapped 云元数据"},
		{"::ffff:8.8.8.8", true, "IPv4-mapped 公网"},
		{"172.15.255.255", true, "私网段外（公网）"},
		{"172.32.0.0", true, "私网段外（公网）"},
		{"100.63.255.255", true, "CGNAT 段外"},
		{"100.128.0.0", true, "CGNAT 段外"},
		{"8.8.8.8", true, "公网 DNS"},
		{"1.1.1.1", true, "公网 DNS"},
		{"114.114.114.114", true, "公网 DNS"},
		{"2001:4860:4860::8888", true, "公网 IPv6"},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("%s: 无法解析为 IP", c.ip)
		}
		if got := isPublicIP(ip); got != c.want {
			t.Errorf("isPublicIP(%s) = %v, want %v (%s)", c.ip, got, c.want, c.why)
		}
	}
}

// TestSSRFGuardBlocksLoopbackByDefault 默认配置下，http_request 访问 127.0.0.1 应被守卫拒绝
func TestSSRFGuardBlocksLoopbackByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("internal secret"))
	}))
	defer srv.Close()

	hr := &HttpRequest{}
	out, err := hr.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err == nil {
		t.Fatalf("expected SSRF guard to block loopback, got output: %s", out)
	}
	if !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("error should mention SSRF guard, got: %v", err)
	}
}

// TestSSRFGuardBlocksLiteralMetadataIP 直接以 IP 字面量访问云元数据地址应被拒绝（不走 DNS）
func TestSSRFGuardBlocksLiteralMetadataIP(t *testing.T) {
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:80/",
		"http://127.0.0.1:1/",
	} {
		hr := &HttpRequest{}
		_, err := hr.Execute(context.Background(), `{"url":"`+u+`","timeout_sec":2}`)
		if err == nil {
			t.Errorf("expected block for %s", u)
			continue
		}
		if !strings.Contains(err.Error(), "SSRF") {
			t.Errorf("expected SSRF error for %s, got: %v", u, err)
		}
	}
}

// TestSSRFGuardAllowedWhenOptIn 显式放开后，127.0.0.1 可访问（供本地开发）
func TestSSRFGuardAllowedWhenOptIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	hr := &HttpRequest{AllowPrivateNetwork: true}
	out, err := hr.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err != nil {
		t.Fatalf("expected opt-in to allow loopback, got: %v", err)
	}
	if !strings.Contains(out, "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// TestSSRFGuardBlocksHostHeaderBypass 通过 headers 无法绕过：目标是真实 IP 127.0.0.1 仍被拒
func TestSSRFGuardBlocksHostHeaderBypass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("bypassed"))
	}))
	defer srv.Close()

	// 用公网 Host 头 + 环回地址：守卫按真实拨号 IP 判定，与 Host 头无关
	hr := &HttpRequest{}
	_, err := hr.Execute(context.Background(), `{"url":"`+srv.URL+`","headers":{"Host":"example.com"}}`)
	if err == nil {
		t.Fatal("expected block despite public Host header")
	}
	if !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected SSRF error, got: %v", err)
	}
}

// TestHttpClientUsesGuard http_get（HttpClient）与 http_request 同样受守卫保护
func TestHttpClientUsesGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	hc := &HttpClient{}
	_, err := hc.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err == nil {
		t.Fatal("expected http_get to be blocked by SSRF guard")
	}
	if !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected SSRF error from http_get, got: %v", err)
	}
}

// TestSSRFGuardInstanceIsolation 验证 AllowPrivateNetwork 实例隔离，互不污染。
func TestSSRFGuardInstanceIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	restricted := &HttpClient{AllowPrivateNetwork: false}
	permissive := &HttpClient{AllowPrivateNetwork: true}

	if _, err := restricted.Execute(context.Background(), `{"url":"`+srv.URL+`"}`); err == nil {
		t.Fatal("expected restricted HttpClient to block loopback")
	}
	if out, err := permissive.Execute(context.Background(), `{"url":"`+srv.URL+`"}`); err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("expected permissive HttpClient to allow loopback, got out=%q err=%v", out, err)
	}
}
