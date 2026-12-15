package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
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
	b := e.brief("abcdefgh", EngineAgy, job, []refFile{{"/data/sessions/abcdefgh/turns/001/01.png", "image abcdefgh-1-1"}})
	for _, want := range []string{
		"A red kite.", "Exactly 2 images", "Aspect ratio 16:9", "Exactly 1600x900 pixels",
		"generate_image", "pass the original file", "image inputs",
		"/data/sessions/abcdefgh/turns/001/01.png (image abcdefgh-1-1)", "never write code",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("brief is missing %q", want)
		}
	}
	c := e.brief("abcdefgh", EngineCodex, job, []refFile{{"/data/x.png", "image abcdefgh-1-1"}})
	if !strings.Contains(c, "built-in image generation tool") || !strings.Contains(c, "view_image") || strings.Contains(c, "Antigravity") {
		t.Errorf("codex brief names the wrong tools:\n%s", c)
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

func TestNativeEdit(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "agy")
	const id = "aabbccdd-1234-1234-1234-123456789abc"
	dir := filepath.Join(root, "brain", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "source.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewGray(image.Rect(0, 0, 64, 80)), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE", root)
	script := `#!/bin/sh
set -eu
id=` + id + `
echo '{"event":"init","conversation_id":"'"$id"'"}'
case "$*" in
  *"--conversation $id"*"turns/001/01.png"*) name=edited ;;
  *"turn 1"*) name=original ;;
  *) exit 1 ;;
esac
cp "$FIXTURE/source.jpg" "$FIXTURE/brain/$id/$name.jpg"
echo '{"event":"result","result":{"status":"SUCCESS","response":"finished"}}'
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DefaultEngine: EngineAgy, AgyBin: cli, BrainDir: filepath.Join(root, "brain"), DataDir: root, JobTimeout: time.Minute, MaxLive: 1}
	run := func(req GenerateRequest) *JobView {
		t.Helper()
		e, err := NewEngine(cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		j, err := e.Generate(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		j, err = e.Wait(t.Context(), j.JobID, 5*time.Second)
		if err != nil || j.State != StateDone || len(j.Images) != 1 || j.Reply != "finished" {
			t.Fatalf("job: %+v, %v", j, err)
		}
		return j
	}
	first := run(GenerateRequest{Prompt: "A kite."})
	if err := os.Remove(filepath.Join(dir, "original.jpg")); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "aaa-old.jpg")
	if err := os.WriteFile(old, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	edit := run(GenerateRequest{SessionID: first.SessionID, Prompt: "Make " + first.Images[0].ID + " blue", Size: "48x32"})
	if img := edit.Images[0]; img.Width != 48 || img.Height != 32 || img.MIME != "image/png" {
		t.Fatalf("edited image: %+v", img)
	}
}

func TestCodexEngine(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "codex")
	const thread = "01a27769-6b26-7ff2-9857-b7cac34160a4"
	out := filepath.Join(root, "codex-home", "generated_images", thread)
	if err := os.MkdirAll(out, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "source.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewGray(image.Rect(0, 0, 64, 80)), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE", root)
	// The first turn starts a thread; the second must resume it by id.
	script := `#!/bin/sh
set -eu
t=` + thread + `
case "$*" in
  "exec resume "*"$t # Image request, turn 2"*) name=second ;;
  "exec --json"*"# Image request, turn 1"*) name=first ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
echo '{"type":"thread.started","thread_id":"'"$t"'"}'
echo '{"type":"item.completed","item":{"id":"i0","type":"error","message":"config warning"}}'
cp "$FIXTURE/source.jpg" "$FIXTURE/codex-home/generated_images/$t/exec-$name.jpg"
echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"made it"}}'
echo '{"type":"turn.completed","usage":{}}'
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DefaultEngine: EngineAgy, CodexBin: cli, CodexHome: filepath.Join(root, "codex-home"), CodexSandbox: "read-only",
		DataDir: root, JobTimeout: time.Minute, MaxLive: 1,
	}
	e, err := NewEngine(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	// agy is the default but is not installed here.
	if _, err := e.Generate(t.Context(), GenerateRequest{Prompt: "A kite."}); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("missing default engine: %v", err)
	}
	run := func(req GenerateRequest) *JobView {
		t.Helper()
		j, err := e.Generate(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		j, err = e.Wait(t.Context(), j.JobID, 5*time.Second)
		if err != nil || j.State != StateDone || len(j.Images) != 1 || j.Reply != "made it" || j.Engine != EngineCodex {
			t.Fatalf("job: %+v, %v", j, err)
		}
		return j
	}
	first := run(GenerateRequest{Prompt: "A kite.", Engine: EngineCodex})
	if _, err := e.Generate(t.Context(), GenerateRequest{SessionID: first.SessionID, Prompt: "x", Engine: EngineAgy}); err == nil {
		t.Fatal("switching a session's engine was accepted")
	}
	second := run(GenerateRequest{SessionID: first.SessionID, Prompt: "Make it blue.", Size: "48x32"})
	if img := second.Images[0]; img.Width != 48 || img.Height != 32 || img.MIME != "image/png" {
		t.Fatalf("second image: %+v", img)
	}
	// A restart reads the engine and thread back from session.json.
	e2, err := NewEngine(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if s := e2.sessions[first.SessionID]; s == nil || s.engine() != EngineCodex || s.CodexThread != thread {
		t.Fatalf("reloaded session: %+v", s)
	}
}
