// Package security 的 Host 与 Origin 校验。
//
// 只绑定 127.0.0.1 不足以防御浏览器发起的攻击：
//   - 任何网页都能向 http://127.0.0.1:8765 发写请求（跨域只阻止读响应，不阻止送达）
//   - DNS rebinding 可以让攻击者域名解析到 127.0.0.1，此时浏览器认为同源
//
// 所以必须有 Host 校验；浏览器发起的请求还要校验 Origin。
// 设计见 docs/security-design.md 第 7 节。
package security

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

var (
	// ErrHostNotAllowed 表示 Host 头不在允许列表内（DNS rebinding 防护）。
	ErrHostNotAllowed = errors.New("request host is not allowed")
	// ErrOriginNotAllowed 表示 Origin 头不在允许列表内（跨站写请求防护）。
	ErrOriginNotAllowed = errors.New("request origin is not allowed")
)

// DefaultAllowedOrigins 是控制台与 Hub 自身在回环地址上的来源。
// 远程 MCP 启用时必须显式追加域名，且同时启用 TLS。
var DefaultAllowedOrigins = []string{
	"http://127.0.0.1:5173",
	"http://localhost:5173",
	"http://127.0.0.1:8765",
	"http://localhost:8765",
}

// isLoopbackHost 判断主机名是否为回环地址。
// 与 internal/config 的同名函数语义一致，但此处是安全边界的一部分，
// 不跨包依赖（避免 security 反向依赖 config）。
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// HostGuard 校验 Host 与 Origin。
type HostGuard struct {
	// allowedHostnames 是不含端口的允许主机名（小写）。
	allowedHostnames map[string]bool
	// allowedOrigins 是完整来源（含 scheme 与端口，小写）。
	allowedOrigins map[string]bool
	// origins 按原始大小写保存，用于生成 CORS 响应头（要回显客户端发来的值）。
	origins []string
}

// NewHostGuard 创建守卫。
//
// listenAddr 用于推导允许的 Host（如 127.0.0.1:8765 → 允许 127.0.0.1、localhost、::1）。
// extraOrigins 用于追加控制台地址等额外来源。
func NewHostGuard(listenAddr string, extraOrigins []string) (*HostGuard, error) {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return nil, fmt.Errorf("parse listen addr %q: %w", listenAddr, err)
	}
	if !isLoopbackHost(host) {
		// 非回环监听时无法用固定主机名白名单，必须由使用方显式提供来源。
		if len(extraOrigins) == 0 {
			return nil, fmt.Errorf(
				"listen addr %q is not loopback; explicit allowed origins are required", listenAddr,
			)
		}
	}

	hostnames := map[string]bool{
		"127.0.0.1": true,
		"localhost": true,
		"::1":       true,
	}

	origins := make([]string, 0, len(DefaultAllowedOrigins)+len(extraOrigins))
	origins = append(origins, DefaultAllowedOrigins...)
	origins = append(origins, extraOrigins...)

	allowedOrigins := make(map[string]bool, len(origins))
	for _, origin := range origins {
		normalized := strings.ToLower(strings.TrimSuffix(origin, "/"))
		if normalized == "" {
			continue
		}
		if _, parseErr := url.Parse(normalized); parseErr != nil {
			return nil, fmt.Errorf("parse allowed origin %q: %w", origin, parseErr)
		}
		allowedOrigins[normalized] = true
	}

	return &HostGuard{
		allowedHostnames: hostnames,
		allowedOrigins:   allowedOrigins,
		origins:          origins,
	}, nil
}

// CheckHost 校验 Host 头。
//
// 只比较主机名部分，不比较端口：同一台机器上 Hub 的端口可能被改，
// 而攻击面不因端口变化而改变。
func (guard *HostGuard) CheckHost(requestHost string) error {
	if requestHost == "" {
		return fmt.Errorf("%w: empty host header", ErrHostNotAllowed)
	}

	hostname := requestHost
	if parsedHost, _, err := net.SplitHostPort(requestHost); err == nil {
		hostname = parsedHost
	}
	hostname = strings.ToLower(strings.Trim(hostname, "[]"))

	if !guard.allowedHostnames[hostname] {
		return fmt.Errorf("%w: %s", ErrHostNotAllowed, requestHost)
	}
	return nil
}

// CheckOrigin 校验 Origin 头。
//
// 无 Origin 头的请求放行：curl、Worker、服务端调用都不带 Origin，
// 而 CSRF 类攻击必然由浏览器发起（一定带 Origin）。
func (guard *HostGuard) CheckOrigin(origin string) error {
	if origin == "" {
		return nil
	}
	normalized := strings.ToLower(strings.TrimSuffix(origin, "/"))
	if !guard.allowedOrigins[normalized] {
		return fmt.Errorf("%w: %s", ErrOriginNotAllowed, origin)
	}
	return nil
}

// Check 同时校验 Host 与 Origin，返回第一个失败原因。
func (guard *HostGuard) Check(request *http.Request) error {
	if err := guard.CheckHost(request.Host); err != nil {
		return err
	}
	return guard.CheckOrigin(request.Header.Get("Origin"))
}

// MatchOrigin 返回应当回显的 CORS 来源；不匹配返回空串。
//
// 不用 "*"：即使当前没有凭据，将来一旦引入 Cookie 或 Token，
// 通配来源就会变成漏洞。
func (guard *HostGuard) MatchOrigin(origin string) string {
	if origin == "" {
		return ""
	}
	normalized := strings.ToLower(strings.TrimSuffix(origin, "/"))
	if !guard.allowedOrigins[normalized] {
		return ""
	}
	for _, candidate := range guard.origins {
		if strings.ToLower(strings.TrimSuffix(candidate, "/")) == normalized {
			return candidate
		}
	}
	return ""
}

// AllowedOrigins 返回允许来源列表，用于 /system/info 展示与排查。
func (guard *HostGuard) AllowedOrigins() []string {
	copied := make([]string, len(guard.origins))
	copy(copied, guard.origins)
	return copied
}
