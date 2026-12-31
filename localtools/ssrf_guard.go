package localtools

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"time"
)

// privateNetworkTimeout 单次 DNS 解析 + 拨号校验的超时，避免被慢 DNS 拖住。
const privateNetworkTimeout = 3 * time.Second

// ssrfGuardTransport 返回带 SSRF 守卫的 http.Transport：在 DialContext 阶段按实际解析出的 IP 判定，
// 覆盖 DNS rebinding（域名解析结果在拨号瞬间才确定）。allowPrivate=true 时退化为默认 Transport。
func ssrfGuardTransport(allowPrivate bool) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if allowPrivate {
		return tr
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("SSRF 守卫：无法解析地址 %q", addr)
		}
		// addr 里的 host 可能已是 IP（无 DNS），直接判定
		if ip := net.ParseIP(host); ip != nil {
			if !isPublicIP(ip) {
				return nil, fmt.Errorf("SSRF 守卫：拒绝访问私网/环回/链路本地地址 %s", host)
			}
			d := &net.Dialer{Timeout: privateNetworkTimeout}
			return d.DialContext(ctx, network, addr)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("SSRF 守卫：域名 %q 无法解析", host)
		}
		dialer := &net.Dialer{Timeout: privateNetworkTimeout}
		for _, ip := range ips {
			if !isPublicIP(ip.IP) {
				return nil, fmt.Errorf("SSRF 守卫：拒绝访问私网/环回/链路本地地址 %s（%s）", ip.IP, host)
			}
		}
		// 全部解析结果都是公网才拨号；逐个 IP 尝试，拨到通过校验的 IP（校验与连接一致）
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, fmt.Errorf("SSRF 守卫：连接 %s 失败: %w", addr, lastErr)
	}
	return tr
}

// isPublicIP 判断 IP 是否为公网可路由地址；以下全部视为非公网并拒绝：
//   - 环回（127/8, ::1）
//   - 私有（10/8, 172.16/12, 192.168/16, fc00::/7）
//   - 链路本地（169.254/16, fe80::/10）—— 含云元数据 169.254.169.254
//   - 未指定（0.0.0.0, ::）、多播、广播、CGNAT、文档/基准测试保留段
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 0: // 0.0.0.0/8 "this network"
			return false
		case ip4[0] == 100 && ip4[1]&0xc0 == 64: // 100.64.0.0/10 CGNAT
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 2: // 192.0.2.0/24 TEST-NET-1
			return false
		case ip4[0] == 198 && ip4[1] == 51 && ip4[2] == 100: // 198.51.100.0/24 TEST-NET-2
			return false
		case ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113: // 203.0.113.0/24 TEST-NET-3
			return false
		case ip4[0] >= 240: // 240.0.0.0/4 保留 + 广播
			return false
		}
		return true
	}
	// IPv6：上面 Is* 已覆盖 ::1、fc00::/7、fe80::/10；再排除 IPv4-mapped 的私网
	if ip6 := ip.To16(); ip6 != nil && bytes.HasPrefix(ip6, v4MappedPrefix) {
		return isPublicIP(net.IP(ip6[12:]))
	}
	return true
}

// v4MappedPrefix 是 IPv4-mapped IPv6 地址的前 12 字节 ::ffff:0:0/96。
var v4MappedPrefix = []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff}
