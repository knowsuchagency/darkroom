// darkroom is an MCP server for native image generation and editing with
// Antigravity or Codex, chosen per session.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

//go:embed dev/host.html
var devHostHTML string

func envList(name string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(name), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func envDuration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: %q is not a duration like 20m", name, v)
	}
	return d, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "darkroom:", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", envOr("DARKROOM_LISTEN", "127.0.0.1:8120"),
		"loopback address that trusts whoever connects; empty turns it off")
	listenAccess := flag.String("listen-access", os.Getenv("DARKROOM_LISTEN_ACCESS"),
		"loopback address for a Cloudflare tunnel; every request must carry a valid Access assertion")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg := Config{
		DataDir:   envOr("DARKROOM_DATA", filepath.Join(home, ".local", "share", "darkroom")),
		BrainDir:  filepath.Join(home, ".gemini", "antigravity-cli", "brain"),
		PublicURL: strings.TrimRight(os.Getenv("DARKROOM_PUBLIC_URL"), "/"),
		MaxLive:   4,

		DefaultEngine: envOr("DARKROOM_ENGINE", EngineAgy),
		AgyModel:      os.Getenv("DARKROOM_AGY_MODEL"),
		AgyEffort:     os.Getenv("DARKROOM_AGY_EFFORT"),
		CodexHome:     envOr("CODEX_HOME", filepath.Join(home, ".codex")),
		CodexSandbox:  envOr("DARKROOM_CODEX_SANDBOX", "read-only"),
		CodexModel:    os.Getenv("DARKROOM_CODEX_MODEL"),
		CodexEffort:   os.Getenv("DARKROOM_CODEX_EFFORT"),
	}
	if cfg.DefaultEngine != EngineAgy && cfg.DefaultEngine != EngineCodex {
		return fmt.Errorf("DARKROOM_ENGINE must be %q or %q", EngineAgy, EngineCodex)
	}
	if cfg.CodexSandbox != "read-only" && cfg.CodexSandbox != "none" {
		return errors.New(`DARKROOM_CODEX_SANDBOX must be "read-only" or "none"`)
	}
	if cfg.DataDir, err = filepath.Abs(cfg.DataDir); err != nil {
		return err
	}
	refFetchConfined = os.Getenv("DARKROOM_EGRESS_CONFINED") == "1"
	if v := os.Getenv("DARKROOM_MAX_LIVE"); v != "" {
		if cfg.MaxLive, err = strconv.Atoi(v); err != nil || cfg.MaxLive < 1 {
			return errors.New("DARKROOM_MAX_LIVE must be a positive number")
		}
	}
	if cfg.JobTimeout, err = envDuration("DARKROOM_JOB_TIMEOUT", 20*time.Minute); err != nil {
		return err
	}
	if cfg.PublicURL != "" {
		if u, err := url.Parse(cfg.PublicURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("DARKROOM_PUBLIC_URL must be an https origin")
		}
	}
	// The local listener trusts whoever connects, so it is loopback or nothing.
	// The access listener verifies every request, so it may sit on any address
	// (inside a container the tunnel reaches it over the bridge).
	if *listen != "" {
		host, _, err := net.SplitHostPort(*listen)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("-listen %s is not a loopback address; it trusts whoever connects", *listen)
		}
	}
	if *listenAccess != "" {
		if _, _, err := net.SplitHostPort(*listenAccess); err != nil {
			return fmt.Errorf("-listen-access %s: %w", *listenAccess, err)
		}
	}
	if *listen == "" && *listenAccess == "" {
		return errors.New("nothing to listen on")
	}

	// Each engine is optional; only the default one must be installed.
	findCLI := func(env, def, engine string) string {
		bin, err := exec.LookPath(envOr(env, def))
		if err == nil {
			bin, err = filepath.Abs(bin)
		}
		if err != nil {
			log.Warn("engine unavailable", "engine", engine, "err", err)
			return ""
		}
		return bin
	}
	cfg.AgyBin = findCLI("DARKROOM_AGY", "agy", EngineAgy)
	cfg.CodexBin = findCLI("DARKROOM_CODEX", "codex", EngineCodex)
	if (cfg.DefaultEngine == EngineAgy && cfg.AgyBin == "") || (cfg.DefaultEngine == EngineCodex && cfg.CodexBin == "") {
		return fmt.Errorf("the default engine, %s, is not installed", engineLabel(cfg.DefaultEngine))
	}

	engine, err := NewEngine(cfg, log)
	if err != nil {
		return err
	}
	engine.Recover()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := newMCPServer(engine, version)
	getServer := func(*http.Request) *mcp.Server { return srv }
	// Stateless: everything worth remembering is in the engine, so a client
	// keeps working across a restart with no MCP session to lose.
	localMCP := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true})
	// Behind the tunnel the Host is the public name, which the SDK's
	// localhost check would refuse; the Access assertion is the proof there.
	accessMCP := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true})

	var servers []*http.Server
	errc := make(chan error, 2)
	serve := func(addr string, h http.Handler, what string) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		// No read or write timeout: a tool call holds its response open for
		// minutes while the engine works.
		s := &http.Server{Handler: h, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, s)
		log.Info("listening", "addr", addr, "role", what)
		go func() { errc <- s.Serve(ln) }()
		return nil
	}
	if *listen != "" {
		if err := serve(*listen, localOnly(routes(engine, localMCP)), "local"); err != nil {
			return err
		}
	}
	if *listenAccess != "" {
		verifier, err := accessVerifierFromEnv()
		if err != nil {
			return err
		}
		if verifier == nil {
			return fmt.Errorf("-listen-access needs %s and %s", accessTeamEnv, accessAUDEnv)
		}
		if err := serve(*listenAccess, requireAccess(verifier, log, routes(engine, accessMCP)), "access"); err != nil {
			return err
		}
	}

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	return nil
}

// requireAccess admits only requests Cloudflare Access signed for this
// application. Reaching the port some other way proves nothing.
func requireAccess(v *accessVerifier, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := v.verifyRequest(r)
		if err != nil {
			log.Warn("access refused", "path", r.URL.Path, "err", err)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		who := id.Email
		if who == "" {
			who = "service:" + id.CommonName
		}
		if r.URL.Path == "/mcp" && r.Method == http.MethodPost {
			log.Info("mcp request", "caller", who)
		}
		next.ServeHTTP(w, r)
	})
}

// localOnly refuses a request whose Host is not this machine's loopback name,
// which is what stops a web page from reaching the local listener by pointing
// a hostname of its own at 127.0.0.1, and refuses cross-site browser requests.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

const pageCSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func routes(e *Engine, mcpHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(v)
	}

	// The gallery page in a browser: the same page the MCP card uses, reading
	// from the two JSON routes below instead of from an MCP host.
	mux.HandleFunc("GET /s/{session}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := e.Gallery(r.PathValue("session"), "", nil); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", pageCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(appHTML))
	})

	mux.HandleFunc("GET /api/sessions/{session}", func(w http.ResponseWriter, r *http.Request) {
		g, err := e.Gallery(r.PathValue("session"), "", nil)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, g)
	})

	mux.HandleFunc("GET /api/jobs/{job}", func(w http.ResponseWriter, r *http.Request) {
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		j, err := e.Wait(r.Context(), r.PathValue("job"), time.Duration(min(max(wait, 0), 25))*time.Second)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, j)
	})

	// DARKROOM_DEV_HOST=1 adds /dev/host, a minimal MCP Apps host for looking
	// at the card without a chat client. Off unless asked for.
	if os.Getenv("DARKROOM_DEV_HOST") == "1" {
		mux.HandleFunc("GET /dev/host", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(devHostHTML))
		})
	}

	mux.HandleFunc("GET /files/{image}", func(w http.ResponseWriter, r *http.Request) {
		variant := "full"
		if r.URL.Query().Get("v") == "preview" {
			variant = "preview"
		}
		id := r.PathValue("image")
		path, mime, err := e.ImagePath(id, variant)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
		if r.URL.Query().Has("download") {
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="darkroom-%s%s"`, id, filepath.Ext(path)))
		}
		http.ServeContent(w, r, "", st.ModTime(), f)
	})

	return mux
}
