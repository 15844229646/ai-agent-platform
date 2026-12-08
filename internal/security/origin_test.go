package security

import (
	"errors"
	"testing"
)

func newGuard(t *testing.T, origins ...string) *HostGuard {
	t.Helper()
	guard, err := NewHostGuard("127.0.0.1:8765", origins)
	if err != nil {
		t.Fatalf("NewHostGuard: %v", err)
	}
	return guard
}

func TestCheckHostAllowsLoopbackVariants(t *testing.T) {
	guard := newGuard(t)

	allowed := []string{
		"127.0.0.1:8765",
		"127.0.0.1",
		"localhost:5173",
		"LOCALHOST:8765",
		"[::1]:8765",
	}
	for _, host := range allowed {
		if err := guard.CheckHost(host); err != nil {
			t.Errorf("expected %q to be allowed, got %v", host, err)
		}
	}
}

// DNS rebinding 的核心用例：攻击者域名解析到 127.0.0.1，
// 浏览器发出的 Host 是攻击者域名而不是 IP。
func TestCheckHostRejectsExternalDomains(t *testing.T) {
	guard := newGuard(t)

	rejected := []string{
		"evil.com:8765",
		"evil.com",
		"attacker.localhost.evil.com:8765",
		"192.168.1.10:8765",
		"",
	}
	for _, host := range rejected {
		if err := guard.CheckHost(host); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("expected %q to be rejected, got %v", host, err)
		}
	}
}

func TestCheckOriginAllowsWhitelisted(t *testing.T) {
	guard := newGuard(t)

	allowed := []string{
		"http://127.0.0.1:5173",
		"http://localhost:5173",
		"http://127.0.0.1:8765",
		"HTTP://LOCALHOST:5173",
		"http://127.0.0.1:5173/",
	}
	for _, origin := range allowed {
		if err := guard.CheckOrigin(origin); err != nil {
			t.Errorf("expected %q to be allowed, got %v", origin, err)
		}
	}
}

func TestCheckOriginRejectsExternal(t *testing.T) {
	guard := newGuard(t)

	rejected := []string{
		"https://evil.com",
		"http://127.0.0.1:8080",
		"null",
		"http://sub.localhost:5173",
	}
	for _, origin := range rejected {
		if err := guard.CheckOrigin(origin); !errors.Is(err, ErrOriginNotAllowed) {
			t.Errorf("expected %q to be rejected, got %v", origin, err)
		}
	}
}

// curl / Worker / 服务端调用不带 Origin，必须放行。
func TestCheckOriginAllowsMissingHeader(t *testing.T) {
	guard := newGuard(t)
	if err := guard.CheckOrigin(""); err != nil {
		t.Fatalf("expected empty origin to be allowed, got %v", err)
	}
}

func TestMatchOriginEchoesWhitelistedOnly(t *testing.T) {
	guard := newGuard(t)

	if actual := guard.MatchOrigin("http://127.0.0.1:5173"); actual != "http://127.0.0.1:5173" {
		t.Errorf("expected echo of whitelisted origin, got %q", actual)
	}
	if actual := guard.MatchOrigin("https://evil.com"); actual != "" {
		t.Errorf("expected empty for non-whitelisted origin, got %q", actual)
	}
	if actual := guard.MatchOrigin(""); actual != "" {
		t.Errorf("expected empty for missing origin, got %q", actual)
	}
}

func TestNonLoopbackListenRequiresExplicitOrigins(t *testing.T) {
	if _, err := NewHostGuard("0.0.0.0:8765", nil); err == nil {
		t.Fatal("expected error for non-loopback listen without explicit origins")
	}

	if _, err := NewHostGuard("0.0.0.0:8765", []string{"https://hub.example.com"}); err != nil {
		t.Fatalf("expected explicit origins to be accepted, got %v", err)
	}
}

func TestExtraOriginsAreAllowed(t *testing.T) {
	guard := newGuard(t, "https://hub.example.com")

	if err := guard.CheckOrigin("https://hub.example.com"); err != nil {
		t.Fatalf("expected extra origin to be allowed, got %v", err)
	}
}
