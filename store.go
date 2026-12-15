package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Job states. A job is one turn of a session: one brief sent to the session's
// image engine and the images that came back.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateDone      = "done"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

type Image struct {
	ID      string `json:"id"`   // <session>-<turn>-<n>
	File    string `json:"file"` // file name inside the turn directory
	Preview string `json:"preview,omitempty"`
	MIME    string `json:"mime"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Bytes   int64  `json:"bytes"`
}

type Job struct {
	ID          string    `json:"id"` // <session>-<turn>
	SessionID   string    `json:"session_id"`
	Turn        int       `json:"turn"`
	Prompt      string    `json:"prompt"`
	Count       int       `json:"count"`
	AspectRatio string    `json:"aspect_ratio,omitempty"`
	Size        string    `json:"size,omitempty"`
	References  []string  `json:"references,omitempty"`
	State       string    `json:"state"`
	Error       string    `json:"error,omitempty"`
	Reply       string    `json:"reply,omitempty"`
	Images      []Image   `json:"images"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	FinishedAt  time.Time `json:"finished_at,omitzero"`

	cancel   bool // cancellation was asked for; not persisted
	stop     context.CancelFunc
	progress string
}

func (j *Job) terminal() bool {
	return j.State == StateDone || j.State == StateFailed || j.State == StateCancelled
}

// Session keeps its own history independently of the CLI's conversation.
type Session struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Engine is EngineAgy or EngineCodex; sessions written before there was a
	// choice have none and are Antigravity's.
	Engine       string    `json:"engine,omitempty"`
	Conversation string    `json:"agy_conversation_id,omitempty"`
	CodexThread  string    `json:"codex_thread_id,omitempty"`
	Closed       bool      `json:"closed,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UsedAt       time.Time `json:"used_at"`
	Jobs         []*Job    `json:"jobs"`
}

func (s *Session) engine() string {
	if s.Engine == EngineCodex {
		return EngineCodex
	}
	return EngineAgy
}

func (s *Session) status() string {
	switch {
	case s.Closed:
		return "closed"
	case s.activeJob() != nil:
		return "live"
	default:
		return "parked"
	}
}

func (s *Session) activeJob() *Job {
	for _, j := range s.Jobs {
		if !j.terminal() {
			return j
		}
	}
	return nil
}

var (
	sessionIDRe = regexp.MustCompile(`^[a-z0-9]{8}$`)
	jobIDRe     = regexp.MustCompile(`^([a-z0-9]{8})-(\d{1,4})$`)
	imageIDRe   = regexp.MustCompile(`^([a-z0-9]{8})-(\d{1,4})-(\d{1,3})$`)
)

func newSessionID() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func jobID(session string, turn int) string { return session + "-" + strconv.Itoa(turn) }

func (e *Engine) sessionDir(id string) string { return filepath.Join(e.cfg.DataDir, "sessions", id) }

func (e *Engine) turnDir(id string, turn int) string {
	return filepath.Join(e.sessionDir(id), "turns", fmt.Sprintf("%03d", turn))
}

// save writes the session's record. Callers hold e.mu.
func (e *Engine) save(s *Session) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(e.sessionDir(s.ID), "session.json")
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

func (e *Engine) load() error {
	root := filepath.Join(e.cfg.DataDir, "sessions")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if !ent.IsDir() || !sessionIDRe.MatchString(ent.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, ent.Name(), "session.json"))
		if err != nil {
			continue
		}
		var s Session
		if json.Unmarshal(b, &s) != nil || s.ID != ent.Name() {
			continue
		}
		e.sessions[s.ID] = &s
	}
	return nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n]) + "…"
}
