// Package mcpsecure 是 E2（进程外 MCP 扩展）的安全策略层：
// 远程 Streamable HTTP MCP 一等公民（默认推荐、只读 scope 起步），
// 第三方本地 stdio MCP 只进「高风险开发者模式」四防线
// （开启强提示、逐连接器授权、首次启动二次确认、常驻红字标识），
// 凭证进系统钥匙串（Windows DPAPI / macOS Keychain，Linux 显式降级）。
//
// 本包只做策略判定与凭证存储抽象，不拉子进程、不发网络请求；
// 宿主（app/cli）负责把判定结果接到各自的启动路径与 UI 上。
package mcpsecure

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Transport 连接器传输方式。
type Transport string

const (
	TransportRemoteHTTP Transport = "http"  // 远程 Streamable HTTP，一等公民
	TransportLocalStdio Transport = "stdio" // 本地子进程，高风险
)

// Origin 连接器来源。内置预设是官方 E0 能力，不走开发者模式；
// 市场/用户自加的第三方 stdio 才受四防线约束。
type Origin string

const (
	OriginBuiltinPreset Origin = "builtin_preset"
	OriginMarket        Origin = "market"
	OriginCustom        Origin = "custom"
	OriginRemoteVendor  Origin = "remote_vendor"
)

// Connector 是策略判定所需的连接器最小描述。
type Connector struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Transport Transport `json:"transport"`
	Origin    Origin    `json:"origin"`
	Command   string    `json:"command,omitempty"` // stdio
	Args      []string  `json:"args,omitempty"`    // stdio
	URL       string    `json:"url,omitempty"`     // http
	Scopes    []string  `json:"scopes,omitempty"`  // http OAuth 请求 scope
}

// Fingerprint 绑定授权的命令指纹：命令/参数一变，旧授权与首次
// 启动确认自动失效，必须重新走防线（防「授权 A、偷换成 B」）。
func (c Connector) Fingerprint() string {
	h := sha256.New()
	h.Write([]byte(c.Command))
	h.Write([]byte{0})
	for _, a := range c.Args {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Grant 是单个连接器的授权记录（逐连接器，绝无全局放行）。
type Grant struct {
	ConnectorID          string    `json:"connector_id"`
	Fingerprint          string    `json:"fingerprint"`
	Authorized           bool      `json:"authorized"`            // 防线二：逐连接器授权
	FirstLaunchConfirmed bool      `json:"first_launch_confirmed"` // 防线三：首次启动二次确认
	LaunchedOnce         bool      `json:"launched_once"`
	WriteScopeAuthorized bool      `json:"write_scope_authorized"` // 写 scope 二次授权
	AuthorizedAt         time.Time `json:"authorized_at,omitempty"`
}

// Decision 是一次启动判定的结果。Blocked 时 Code/Message/Hint
// 直接给 UI 做人话错误卡；Requires 指明用户下一步要做的动作。
type Decision struct {
	Allowed  bool     `json:"allowed"`
	Code     string   `json:"code,omitempty"`
	Message  string   `json:"message,omitempty"`
	Hint     string   `json:"hint,omitempty"`
	Requires string   `json:"requires,omitempty"` // enable_developer_mode|authorize_connector|confirm_first_launch|authorize_write_scope|fix_url
	Warnings []string `json:"warnings,omitempty"`
}

// DeveloperModeWarning 是防线一的强提示文案，开启时必须明示。
const DeveloperModeWarning = "高风险开发者模式：本地 stdio MCP 连接器等同在本机运行外部程序，" +
	"它能以你的身份读写文件、访问网络、调用其他程序，Flintway 无法沙箱隔离它。" +
	"只对你完全信任来源的连接器逐个授权；不需要时请关闭开发者模式。"

// Banner 是防线四的常驻红字标识后端状态：开发者模式开着就常驻
// 可见（设置页/连接器列表顶部），不随某次启动消失。
type Banner struct {
	Visible          bool     `json:"visible"`
	Level            string   `json:"level,omitempty"` // danger
	Text             string   `json:"text,omitempty"`
	StdioConnectors  []string `json:"stdio_connectors,omitempty"` // 已授权的第三方 stdio 连接器 id
}

// Policy 持有开发者模式开关与逐连接器授权，可 JSON 持久化。
type Policy struct {
	mu            sync.Mutex
	DeveloperMode bool              `json:"developer_mode"`
	Grants        map[string]*Grant `json:"grants,omitempty"`
	nowFn         func() time.Time
}

// NewPolicy 创建空策略（开发者模式关、无任何授权——零信任默认）。
func NewPolicy() *Policy {
	return &Policy{Grants: map[string]*Grant{}, nowFn: time.Now}
}

func (p *Policy) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// EnableDeveloperMode 开启开发者模式。acknowledged 必须为 true
// （用户已读强提示并明确确认），否则拒绝并回强提示文案。
func (p *Policy) EnableDeveloperMode(acknowledged bool) error {
	if !acknowledged {
		return fmt.Errorf("%s", DeveloperModeWarning)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.DeveloperMode = true
	return nil
}

// DisableDeveloperMode 关闭开发者模式。已有授权记录保留（再开时
// 仍逐个有效），但关闭期间一切第三方 stdio 启动被拦。
func (p *Policy) DisableDeveloperMode() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.DeveloperMode = false
}

// IsDeveloperMode 返回开发者模式是否开启。
func (p *Policy) IsDeveloperMode() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.DeveloperMode
}

// AuthorizeConnector 防线二：逐连接器授权。开发者模式未开时拒绝
// （防线顺序不可跳）。授权绑定当前命令指纹。
func (p *Policy) AuthorizeConnector(c Connector) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.DeveloperMode {
		return fmt.Errorf("开发者模式未开启，不能授权本地连接器")
	}
	g := p.grantLocked(c)
	g.Authorized = true
	g.Fingerprint = c.Fingerprint()
	g.AuthorizedAt = p.now()
	return nil
}

// ConfirmFirstLaunch 防线三：首次启动二次确认，与授权是两个独立
// 动作（授权时看的是来源，首次启动时再看一遍实际命令）。
func (p *Policy) ConfirmFirstLaunch(c Connector) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.Grants[c.ID]
	if g == nil || !g.Authorized || g.Fingerprint != c.Fingerprint() {
		return fmt.Errorf("连接器尚未授权（或命令已变更），请先逐个授权再确认首次启动")
	}
	g.FirstLaunchConfirmed = true
	return nil
}

// AuthorizeWriteScope 写 scope 二次授权（与只读默认分离）。
func (p *Policy) AuthorizeWriteScope(connectorID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.Grants[connectorID]
	if g == nil {
		g = &Grant{ConnectorID: connectorID}
		p.Grants[connectorID] = g
	}
	g.WriteScopeAuthorized = true
}

// SetWriteScopeAuthorized 设置写 scope 二次授权状态（撤销时
// 保留 stdio 授权/确认记录，两者独立）。
func (p *Policy) SetWriteScopeAuthorized(connectorID string, authorized bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Grants == nil {
		p.Grants = map[string]*Grant{}
	}
	g := p.Grants[connectorID]
	if g == nil {
		g = &Grant{ConnectorID: connectorID}
		p.Grants[connectorID] = g
	}
	g.WriteScopeAuthorized = authorized
}

// RevokeConnector 撤销某连接器全部授权（授权/确认/写 scope）。
func (p *Policy) RevokeConnector(connectorID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.Grants, connectorID)
}

// MarkLaunched 宿主在连接器成功启动后调用，记录已启动过。
func (p *Policy) MarkLaunched(c Connector) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.Grants[c.ID]; g != nil && g.Fingerprint == c.Fingerprint() {
		g.LaunchedOnce = true
	}
}

func (p *Policy) grantLocked(c Connector) *Grant {
	if p.Grants == nil {
		p.Grants = map[string]*Grant{}
	}
	g := p.Grants[c.ID]
	if g == nil {
		g = &Grant{ConnectorID: c.ID}
		p.Grants[c.ID] = g
	}
	if g.Fingerprint != "" && g.Fingerprint != c.Fingerprint() {
		// 命令已变更：旧授权/确认失效，写 scope 授权保留（与命令无关）。
		write := g.WriteScopeAuthorized
		*g = Grant{ConnectorID: c.ID, WriteScopeAuthorized: write}
	}
	return g
}

// GrantOf 返回某连接器授权记录的副本（不存在返回 nil）。
func (p *Policy) GrantOf(connectorID string) *Grant {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.Grants[connectorID]; g != nil {
		cp := *g
		return &cp
	}
	return nil
}

// Banner 防线四：开发者模式开启即常驻红字，并列出已授权的
// 第三方 stdio 连接器，让用户随时知道「现在处于高风险状态」。
func (p *Policy) Banner() Banner {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.DeveloperMode {
		return Banner{Visible: false}
	}
	var ids []string
	for id, g := range p.Grants {
		if g != nil && g.Authorized {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return Banner{
		Visible:         true,
		Level:           "danger",
		Text:            "高风险开发者模式已开启：本地 stdio 连接器等同在本机运行外部程序",
		StdioConnectors: ids,
	}
}

// CheckStart 启动前判定。远程 HTTP 一等公民：只校验 URL 安全与
// scope 分级；第三方 stdio 依次过四防线的前三道（第四道是 Banner）。
func (p *Policy) CheckStart(c Connector) Decision {
	if c.Transport == TransportRemoteHTTP {
		return p.checkRemote(c)
	}
	// 内置预设是官方 E0 能力，不进开发者模式。
	if c.Origin == OriginBuiltinPreset {
		return Decision{Allowed: true}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	name := c.Name
	if name == "" {
		name = c.ID
	}
	if !p.DeveloperMode {
		return Decision{
			Code:     "stdio_developer_mode_off",
			Message:  fmt.Sprintf("「%s」是本地 stdio 连接器，默认不运行", name),
			Hint:     "本地连接器等同在本机运行外部程序。如确需使用，请到设置开启「高风险开发者模式」后逐个授权；优先考虑厂商的远程 MCP 服务",
			Requires: "enable_developer_mode",
		}
	}
	g := p.Grants[c.ID]
	if g == nil || !g.Authorized || g.Fingerprint != c.Fingerprint() {
		msg := fmt.Sprintf("「%s」尚未逐个授权", name)
		if g != nil && g.Authorized {
			msg = fmt.Sprintf("「%s」的启动命令已变更，旧授权已失效", name)
		}
		return Decision{
			Code:     "stdio_not_authorized",
			Message:  msg,
			Hint:     fmt.Sprintf("请核对来源后单独授权该连接器（命令：%s %s）", c.Command, strings.Join(c.Args, " ")),
			Requires: "authorize_connector",
		}
	}
	if !g.FirstLaunchConfirmed {
		return Decision{
			Code:     "stdio_first_launch_unconfirmed",
			Message:  fmt.Sprintf("首次启动「%s」需要再确认一次", name),
			Hint:     fmt.Sprintf("它将以你的身份在本机运行：%s %s。确认来源可信后再启动", c.Command, strings.Join(c.Args, " ")),
			Requires: "confirm_first_launch",
		}
	}
	return Decision{Allowed: true, Warnings: []string{"高风险开发者模式：该连接器等同在本机运行外部程序"}}
}

// checkRemote 远程 HTTP：https 必需（本机 localhost 除外），
// scope 只读默认、写 scope 需二次授权。
func (p *Policy) checkRemote(c Connector) Decision {
	u, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return Decision{
			Code:     "remote_url_invalid",
			Message:  "远程 MCP 服务地址无效",
			Hint:     "请填写厂商提供的 https:// 开头的 Streamable HTTP 端点",
			Requires: "fix_url",
		}
	}
	var warnings []string
	if u.Scheme == "http" {
		if !isLocalhost(u.Hostname()) {
			return Decision{
				Code:     "remote_url_not_https",
				Message:  "远程 MCP 服务必须使用 https",
				Hint:     "http 明文传输会暴露授权 token 与数据，请改用厂商的 https 端点（本机 localhost 调试除外）",
				Requires: "fix_url",
			}
		}
		warnings = append(warnings, "本机 http 端点仅适合调试，token 以明文在本机传输")
	}
	if write := WriteScopes(c.Scopes); len(write) > 0 {
		p.mu.Lock()
		authorized := p.Grants[c.ID] != nil && p.Grants[c.ID].WriteScopeAuthorized
		p.mu.Unlock()
		if !authorized {
			return Decision{
				Code:     "write_scope_not_authorized",
				Message:  fmt.Sprintf("该服务请求了写权限（%s），默认只授予只读", strings.Join(write, "、")),
				Hint:     "写权限意味着它能修改/删除你在该服务里的数据。确认需要后再单独授权写权限，或改用只读 scope 重新授权",
				Requires: "authorize_write_scope",
				Warnings: warnings,
			}
		}
	}
	return Decision{Allowed: true, Warnings: warnings}
}

func isLocalhost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// MarshalJSON 持久化（不含锁与时钟）。
func (p *Policy) MarshalJSON() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	type alias Policy
	return json.Marshal(&struct{ *alias }{alias: (*alias)(p)})
}

// UnmarshalJSON 恢复持久化状态。
func (p *Policy) UnmarshalJSON(raw []byte) error {
	type alias Policy
	aux := &struct{ *alias }{alias: (*alias)(p)}
	if err := json.Unmarshal(raw, aux); err != nil {
		return err
	}
	if p.Grants == nil {
		p.Grants = map[string]*Grant{}
	}
	if p.nowFn == nil {
		p.nowFn = time.Now
	}
	return nil
}
