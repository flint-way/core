package mcpsecure

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeProtector struct{ isDegraded bool }

func (f fakeProtector) backend() string {
	if f.isDegraded {
		return "plaintext-file-0600-degraded"
	}
	return "fake-keychain"
}
func (f fakeProtector) degraded() bool { return f.isDegraded }
func (f fakeProtector) note() string   { return "note" }
func (f fakeProtector) protect(p string) (string, error) {
	if f.isDegraded {
		return p, nil
	}
	return "enc:" + p, nil
}
func (f fakeProtector) unprotect(s string) (string, error) {
	return strings.TrimPrefix(s, "enc:"), nil
}

func TestFileSecretStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := newFileSecretStore(dir, fakeProtector{}, false)
	if err := s.Set("oauth:c1", "tok-123"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("oauth:c1")
	if err != nil || got != "tok-123" {
		t.Fatalf("round trip: %q %v", got, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "mcp_secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"tok-123"`) {
		t.Fatal("protected store must not contain plaintext token")
	}
	if info, _ := os.Stat(filepath.Join(dir, "mcp_secrets.json")); info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file perm = %o, want 600", info.Mode().Perm())
	}
	if _, err := s.Get("oauth:missing"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("missing should be ErrSecretNotFound: %v", err)
	}
	if err := s.Delete("oauth:c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("oauth:c1"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal("deleted secret must be gone")
	}
}

func TestDegradedStoreNeedsExplicitAllow(t *testing.T) {
	dir := t.TempDir()
	s := newFileSecretStore(dir, fakeProtector{isDegraded: true}, false)
	if !s.Degraded() {
		t.Fatal("degraded flag must be explicit")
	}
	if err := s.Set("oauth:c1", "tok"); !errors.Is(err, ErrDegradedStorage) {
		t.Fatalf("degraded write without allow must refuse: %v", err)
	}
	allowed := newFileSecretStore(dir, fakeProtector{isDegraded: true}, true)
	if err := allowed.Set("oauth:c1", "tok"); err != nil {
		t.Fatal(err)
	}
	if got, _ := allowed.Get("oauth:c1"); got != "tok" {
		t.Fatalf("allowed degraded round trip: %q", got)
	}
}

func TestClassifyTokenError(t *testing.T) {
	cases := []struct {
		status int
		raw    string
		code   string
	}{
		{400, "invalid_grant: token expired", "token_expired"},
		{401, "invalid_token revoked", "token_revoked"},
		{401, "unauthorized", "token_invalid"},
		{403, "insufficient_scope", "token_forbidden"},
		{0, "refresh token has expired", "token_expired"},
	}
	for _, tc := range cases {
		te := ClassifyTokenError(tc.status, errors.New(tc.raw), "Notion")
		if te == nil || te.Code != tc.code {
			t.Errorf("%q -> %+v, want code %s", tc.raw, te, tc.code)
			continue
		}
		if !strings.Contains(te.Message, "Notion") || te.Hint == "" {
			t.Errorf("%q human text incomplete: %+v", tc.raw, te)
		}
		if strings.Contains(te.Message, "invalid_grant") {
			t.Errorf("raw oauth error leaked to user text: %q", te.Message)
		}
	}
	if te := ClassifyTokenError(500, errors.New("connection refused"), "X"); te != nil {
		t.Fatalf("non-token error must classify nil: %+v", te)
	}
}
