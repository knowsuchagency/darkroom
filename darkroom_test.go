package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testAUD = "aud-of-this-app"

func testVerifier(t *testing.T) (*accessVerifier, func(claims map[string]any) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kid": "k1", "kty": "RSA",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	v, err := newAccessVerifier("team", []string{testAUD})
	if err != nil {
		t.Fatal(err)
	}
	v.fetch = func(string) ([]byte, error) { return jwks, nil }
	sign := func(claims map[string]any) string {
		seg := func(x any) string { b, _ := json.Marshal(x); return base64.RawURLEncoding.EncodeToString(b) }
		body := seg(map[string]string{"alg": "RS256", "kid": "k1"}) + "." + seg(claims)
		sum := sha256.Sum256([]byte(body))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return body + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	return v, sign
}

func goodClaims() map[string]any {
	return map[string]any{
		"iss": "https://team.cloudflareaccess.com", "aud": []string{testAUD},
		"exp": time.Now().Add(time.Hour).Unix(), "email": "someone@example.com",
	}
}

func TestAccessGate(t *testing.T) {
	v, sign := testVerifier(t)
	reached := false
	h := requireAccess(v, slog.New(slog.DiscardHandler), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	call := func(token string) int {
		reached = false
		r := httptest.NewRequest("GET", "/healthz", nil)
		if token != "" {
			r.Header.Set(accessJWTHdr, token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	if code := call(sign(goodClaims())); code != 200 || !reached {
		t.Fatalf("a valid assertion was refused: %d", code)
	}
	otherApp := goodClaims()
	otherApp["aud"] = []string{"some-other-app"}
	expired := goodClaims()
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	otherTeam := goodClaims()
	otherTeam["iss"] = "https://evil.cloudflareaccess.com"
	tampered := sign(goodClaims())
	tampered = tampered[:len(tampered)-4] + "AAAA"
	for name, token := range map[string]string{
		"no assertion": "", "another application": sign(otherApp), "expired": sign(expired),
		"another team": sign(otherTeam), "bad signature": tampered, "garbage": "a.b.c",
	} {
		if code := call(token); code != 403 || reached {
			t.Errorf("%s: got %d, reached=%v; want 403 and not reached", name, code, reached)
		}
	}
}

func TestLocalOnly(t *testing.T) {
	h := localOnly(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for host, want := range map[string]int{"127.0.0.1:8120": 200, "localhost:8120": 200, "[::1]:8120": 200, "evil.example": 421, "darkroom.example.com": 421} {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Host %s: got %d, want %d", host, w.Code, want)
		}
	}
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Host = "127.0.0.1:8120"
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("cross-site request: got %d, want 403", w.Code)
	}
}

func TestPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.86.22.100": false, "::1": false, "fd7a:115c:a1e0::1": false, "0.0.0.0": false,
	} {
		if got := publicIP(net.ParseIP(ip)); got != want {
			t.Errorf("publicIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestBriefAndIDs(t *testing.T) {
	e := &Engine{cfg: Config{DataDir: "/data"}}
	job := &Job{Turn: 2, Prompt: "A red kite.", Count: 2, AspectRatio: "16:9", Size: "1600x900"}
	b := e.brief("abcdefgh", job, []refFile{{"/data/sessions/abcdefgh/turns/001/01.png", "image abcdefgh-1-1"}})
	for _, want := range []string{
		"A red kite.", "Exactly 2 images", "Aspect ratio 16:9", "Exactly 1600x900 pixels",
		"/data/sessions/abcdefgh/turns/002/01.png", "/data/sessions/abcdefgh/turns/002/02.png",
		"/data/sessions/abcdefgh/turns/001/01.png (image abcdefgh-1-1)", "never write code",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("brief is missing %q", want)
		}
	}
	if !sessionIDRe.MatchString(newSessionID()) {
		t.Error("newSessionID does not match sessionIDRe")
	}
	for _, bad := range []string{"../etc/passwd", "abcdefgh-1-1/..", "ABCDEFGH-1-1", "abcdefgh-1"} {
		if imageIDRe.MatchString(bad) {
			t.Errorf("%q passed as an image id", bad)
		}
	}
	if _, err := decodeDataURI("data:image/png,plain"); err == nil {
		t.Error("a data: URI that is not base64 was accepted")
	}
}

func TestCodexConversation(t *testing.T) {
	home := t.TempDir()
	day := filepath.Join(home, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, id, cwd string, mod time.Time) {
		line := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", id, cwd)
		p := filepath.Join(day, name)
		if err := os.WriteFile(p, []byte(line+`{"type":"event_msg"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write("rollout-a-old.jsonl", "old", "/data/sessions/s1", now.Add(-time.Hour))
	write("rollout-b-new.jsonl", "new", "/data/sessions/s1", now.Add(-time.Minute))
	write("rollout-c-other.jsonl", "other", "/data/sessions/s2", now)

	e := &Engine{cfg: Config{CodexHome: home}}
	if got := e.codexConversation("/data/sessions/s1", now.Add(-2*time.Hour)); got != "new" {
		t.Errorf("newest log in the directory: got %q, want new", got)
	}
	if got := e.codexConversation("/data/sessions/s1", now.Add(-30*time.Second)); got != "" {
		t.Errorf("logs older than notBefore count: got %q", got)
	}
	if got := e.codexConversation("/data/sessions/s3", time.Time{}); got != "" {
		t.Errorf("a directory with no log: got %q", got)
	}
}
