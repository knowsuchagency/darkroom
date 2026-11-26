package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type Config struct {
	DataDir    string
	CodexHome  string
	Workspace  string // herdr workspace label that holds every session's tab
	PublicURL  string // https origin the access listener is reached at, or ""
	MaxLive    int    // Codex panes open at once
	IdleTTL    time.Duration
	JobTimeout time.Duration

	// CodexSandbox is "workspace-write" (Codex confines its own commands) or
	// "none", for when the whole server already runs in a container that is
	// the sandbox. CodexModel and CodexEffort override Codex's config when set.
	CodexSandbox string
	CodexModel   string
	CodexEffort  string
}

// Engine owns the sessions: their directories, their Codex panes in herdr and
// the jobs running in them. Everything it remembers is on disk, so a restart
// picks up where it stopped.
type Engine struct {
	cfg Config
	h   *Herdr
	log *slog.Logger

	mu       sync.Mutex
	sessions map[string]*Session
	done     map[string]chan struct{} // job id -> closed when the job ends

	startMu sync.Mutex // one pane is opened or closed at a time
}

func NewEngine(cfg Config, h *Herdr, log *slog.Logger) (*Engine, error) {
	e := &Engine{cfg: cfg, h: h, log: log, sessions: map[string]*Session{}, done: map[string]chan struct{}{}}
	if err := e.load(); err != nil {
		return nil, err
	}
	return e, nil
}

type GenerateRequest struct {
	SessionID   string
	Title       string
	Prompt      string
	Count       int
	AspectRatio string
	Size        string
	References  []string
}

var (
	sizeRe   = regexp.MustCompile(`^\d{2,5}x\d{2,5}$`)
	aspectRe = regexp.MustCompile(`^\d{1,3}:\d{1,3}$`)
	// An image id mentioned in the prompt, e.g. "make k7f2q9xa-2-1 warmer".
	promptImageRe = regexp.MustCompile(`\b[a-z0-9]{8}-\d{1,4}-\d{1,3}\b`)
)

const (
	maxPrompt = 20000
	maxCount  = 8
	maxRefs   = 12
)

// Generate starts a job and returns at once; Wait follows it.
func (e *Engine) Generate(ctx context.Context, req GenerateRequest) (*JobView, error) {
	req.Prompt = strings.TrimSpace(req.Prompt)
	switch {
	case req.Prompt == "":
		return nil, errors.New("prompt is empty")
	case len(req.Prompt) > maxPrompt:
		return nil, fmt.Errorf("prompt is longer than %d characters", maxPrompt)
	case req.Count < 0 || req.Count > maxCount:
		return nil, fmt.Errorf("count must be 1 to %d", maxCount)
	case req.Size != "" && !sizeRe.MatchString(req.Size):
		return nil, errors.New(`size must look like "1536x1024"`)
	case req.AspectRatio != "" && !aspectRe.MatchString(req.AspectRatio):
		return nil, errors.New(`aspect_ratio must look like "16:9"`)
	}
	if req.Count == 0 {
		req.Count = 1
	}
	refs := append([]string{}, req.References...)
	for _, id := range promptImageRe.FindAllString(req.Prompt, -1) {
		if !contains(refs, id) {
			refs = append(refs, id)
		}
	}
	if len(refs) > maxRefs {
		return nil, fmt.Errorf("at most %d reference images", maxRefs)
	}

	now := time.Now()
	e.mu.Lock()
	var s *Session
	created := false
	if req.SessionID != "" {
		s = e.sessions[req.SessionID]
		switch {
		case s == nil:
			e.mu.Unlock()
			return nil, fmt.Errorf("no session %q", req.SessionID)
		case s.Closed:
			e.mu.Unlock()
			return nil, fmt.Errorf("session %s is closed; leave session_id out to start a new one", s.ID)
		}
		if a := s.activeJob(); a != nil {
			e.mu.Unlock()
			return nil, fmt.Errorf("session %s is busy with job %s; wait for it, cancel it, or leave session_id out to start another session", s.ID, a.ID)
		}
	} else {
		title := clip(req.Title, 60)
		if title == "" {
			title = clip(req.Prompt, 40)
		}
		s = &Session{ID: newSessionID(), Title: title, CreatedAt: now}
		e.sessions[s.ID] = s
		created = true
	}
	turn := len(s.Jobs) + 1
	job := &Job{
		ID: jobID(s.ID, turn), SessionID: s.ID, Turn: turn,
		Prompt: req.Prompt, Count: req.Count, AspectRatio: req.AspectRatio, Size: req.Size,
		State: StateQueued, Images: []Image{}, CreatedAt: now,
	}
	sid, dir := s.ID, e.turnDir(s.ID, turn)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		if created {
			delete(e.sessions, sid)
		}
		e.mu.Unlock()
		return nil, err
	}
	s.Jobs = append(s.Jobs, job)
	s.UsedAt = now
	e.done[job.ID] = make(chan struct{})
	e.save(s)
	e.mu.Unlock()

	// Fetching references can take a while, so it happens outside the lock.
	paths, err := e.ingestRefs(ctx, sid, refs)
	if err != nil {
		e.mu.Lock()
		if created {
			delete(e.sessions, sid)
			delete(e.done, job.ID)
			e.mu.Unlock()
			_ = os.RemoveAll(e.sessionDir(sid))
		} else {
			e.mu.Unlock()
			e.finish(sid, job.ID, StateFailed, err.Error(), "", nil)
		}
		return nil, err
	}
	brief := filepath.Join(dir, "BRIEF.md")
	if err := os.WriteFile(brief, []byte(e.brief(sid, job, paths)), 0o600); err != nil {
		e.finish(sid, job.ID, StateFailed, err.Error(), "", nil)
		return nil, err
	}
	e.mu.Lock()
	job.References = refs
	e.save(s)
	view := e.jobView(job)
	e.mu.Unlock()

	go e.run(sid, job.ID, brief)
	return view, nil
}

func (e *Engine) brief(sid string, job *Job, refs []refFile) string {
	dir := e.turnDir(sid, job.Turn)
	var b strings.Builder
	fmt.Fprintf(&b, "# Image request, turn %d\n\n%s\n\n## Deliverables\n\n", job.Turn, job.Prompt)
	if job.Count == 1 {
		b.WriteString("- Exactly 1 image.\n")
	} else {
		fmt.Fprintf(&b, "- Exactly %d images, each a clearly different take on the request.\n", job.Count)
	}
	if job.AspectRatio != "" {
		fmt.Fprintf(&b, "- Aspect ratio %s.\n", job.AspectRatio)
	}
	if job.Size != "" {
		fmt.Fprintf(&b, "- Exactly %s pixels. Generate at the nearest shape, then crop or resize to that size.\n", job.Size)
	}
	b.WriteString("- Save each as a PNG at exactly these paths:\n")
	for i := 1; i <= job.Count; i++ {
		fmt.Fprintf(&b, "  - %s\n", filepath.Join(dir, fmt.Sprintf("%02d.png", i)))
	}
	if len(refs) > 0 {
		b.WriteString("\n## Reference images\n\nOpen each one at full size before you start.\n\n")
		for _, r := range refs {
			fmt.Fprintf(&b, "- %s (%s)\n", r.Path, r.Label)
		}
	}
	fmt.Fprintf(&b, `
## Rules

- Use your built-in image generation tool. Raster only: never write code, SVG or a drawing script to
  produce the artwork. Cropping, resizing or converting a generated image with ImageMagick is fine.
- Write nothing outside %s.
- Earlier turns of this conversation are under %s, one numbered folder per turn. When the request
  points at an earlier image, open that file and keep what was good about it unless told otherwise.
- If the request cannot be done, save nothing and say why in one or two sentences.
- When finished, reply with one line per saved file: its file name and a short description.
`, dir, filepath.Join(e.sessionDir(sid), "turns"))
	return b.String()
}

// run opens (or resumes) the session's Codex pane, sends the brief and waits.
func (e *Engine) run(sid, jid, brief string) {
	ctx := context.Background()
	pane, err := e.ensureLive(ctx, sid)
	if err != nil {
		e.finish(sid, jid, StateFailed, err.Error(), "", nil)
		return
	}
	e.mu.Lock()
	job := e.job(jid)
	if job == nil {
		e.mu.Unlock()
		return
	}
	if job.cancel {
		e.mu.Unlock()
		e.finish(sid, jid, StateCancelled, "", "", nil)
		return
	}
	job.State, job.StartedAt = StateRunning, time.Now()
	e.save(e.sessions[sid])
	e.mu.Unlock()

	text := "Read " + brief + " and do exactly what it says. Raster image generation only: no code, no SVG."
	info, err := e.h.Prompt(ctx, pane, text, e.cfg.JobTimeout)
	e.settle(ctx, sid, jid, pane, info, err)
}

// settle turns what herdr said about the finished turn, and what is on disk,
// into the job's final state.
func (e *Engine) settle(ctx context.Context, sid, jid, pane string, info *AgentInfo, err error) {
	problem := ""
	switch {
	case err != nil && (herdrCode(err) == "timeout" || errors.Is(err, context.DeadlineExceeded)):
		problem = fmt.Sprintf("Codex was still working after %s and was interrupted.", e.cfg.JobTimeout)
		_ = e.h.SendKeys(ctx, pane, "esc")
	case err != nil:
		problem = err.Error()
	case info != nil && info.Status == "blocked":
		problem = "Codex stopped at a question that cannot be answered from here."
	}
	if problem != "" && pane != "" {
		if screen := e.h.Screen(ctx, pane, 12); screen != "" {
			problem += "\nLast lines of its screen:\n" + screen
		}
	}

	e.mu.Lock()
	s, job := e.sessions[sid], e.job(jid)
	if s == nil || job == nil {
		e.mu.Unlock()
		return
	}
	if info != nil && info.AgentSession.Value != "" {
		s.CodexID = info.AgentSession.Value
	}
	codexID, since, turn, cancelled := s.CodexID, job.StartedAt, job.Turn, job.cancel
	e.mu.Unlock()

	images := e.collect(sid, turn, codexID, since)
	reply := e.lastReply(codexID, since)

	state := StateDone
	switch {
	case cancelled:
		state, problem = StateCancelled, ""
	case len(images) == 0 && problem == "":
		state, problem = StateFailed, "Codex finished without saving an image."
	case len(images) == 0:
		state = StateFailed
	}
	e.finish(sid, jid, state, problem, reply, images)
}

func (e *Engine) finish(sid, jid, state, problem, reply string, images []Image) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, job := e.sessions[sid], e.job(jid)
	if s == nil || job == nil || job.terminal() {
		return
	}
	job.State, job.Error, job.Reply, job.FinishedAt = state, problem, reply, time.Now()
	if images != nil {
		job.Images = images
	}
	s.UsedAt = job.FinishedAt
	e.save(s)
	if ch := e.done[jid]; ch != nil {
		close(ch)
		delete(e.done, jid)
	}
	e.log.Info("job finished", "job", jid, "state", state, "images", len(job.Images))
}

// job finds a job by id. Callers hold e.mu.
func (e *Engine) job(jid string) *Job {
	m := jobIDRe.FindStringSubmatch(jid)
	if m == nil {
		return nil
	}
	s := e.sessions[m[1]]
	if s == nil {
		return nil
	}
	for _, j := range s.Jobs {
		if j.ID == jid {
			return j
		}
	}
	return nil
}

func (e *Engine) codexArgs(dir, codexID string) []string {
	var args []string
	if codexID != "" {
		args = append(args, "resume", codexID)
	}
	// Nobody is at the terminal to approve anything, so a refused command goes
	// back to the model. The trust override stands in for the "do you trust
	// this directory" screen, which would swallow the prompt.
	if e.cfg.CodexSandbox == "none" {
		// The hooks are the ones herdr's Codex integration installs, which is
		// how herdr learns the conversation id a parked session resumes by.
		args = append(args, "--dangerously-bypass-approvals-and-sandbox", "--dangerously-bypass-hook-trust")
	} else {
		args = append(args, "-a", "never", "-s", "workspace-write")
	}
	if e.cfg.CodexModel != "" {
		args = append(args, "-m", e.cfg.CodexModel)
	}
	if e.cfg.CodexEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", e.cfg.CodexEffort))
	}
	return append(args, "-c", fmt.Sprintf("projects.%q.trust_level=%q", dir, "trusted"))
}

// ensureLive returns the session's Codex pane, opening one when it is parked
// or its pane has gone away, resuming the Codex conversation when it can.
func (e *Engine) ensureLive(ctx context.Context, sid string) (string, error) {
	e.startMu.Lock()
	defer e.startMu.Unlock()

	e.mu.Lock()
	s := e.sessions[sid]
	if s == nil {
		e.mu.Unlock()
		return "", errors.New("session is gone")
	}
	pane, tab, codexID, title := s.PaneID, s.TabID, s.CodexID, s.Title
	e.mu.Unlock()
	dir := e.sessionDir(sid)

	if pane != "" {
		info, err := e.h.Pane(ctx, pane)
		if err == nil && info.Agent == "codex" && info.Cwd == dir {
			return pane, nil
		}
		if err == nil && info.Cwd == dir {
			_ = e.h.CloseTab(ctx, tab) // our tab, but Codex has exited
		}
		e.setPane(sid, "", "")
	}
	if err := e.makeRoom(ctx, sid); err != nil {
		return "", err
	}

	label := sid + " " + clip(title, 24)
	start := func(codexID string) (string, string, error) {
		pane, tab, err := e.h.NewTab(ctx, e.cfg.Workspace, dir, label)
		if err != nil {
			return "", "", fmt.Errorf("opening a herdr tab: %w", err)
		}
		if _, err := e.h.StartAgent(ctx, "dr-"+sid, pane, e.codexArgs(dir, codexID)); err != nil {
			screen := e.h.Screen(ctx, pane, 12)
			_ = e.h.CloseTab(ctx, tab)
			return "", "", fmt.Errorf("starting Codex: %w\n%s", err, screen)
		}
		return pane, tab, nil
	}
	pane, tab, err := start(codexID)
	if err != nil && codexID != "" {
		// The old conversation would not resume. A fresh one still has every
		// earlier image on disk, and the brief says where they are.
		e.log.Warn("codex resume failed, starting fresh", "session", sid, "err", err)
		pane, tab, err = start("")
		if err == nil {
			e.mu.Lock()
			if s := e.sessions[sid]; s != nil {
				s.CodexID = ""
			}
			e.mu.Unlock()
		}
	}
	if err != nil {
		return "", err
	}
	e.setPane(sid, pane, tab)
	e.log.Info("session live", "session", sid, "pane", pane, "resumed", codexID != "")
	return pane, nil
}

func (e *Engine) setPane(sid, pane, tab string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.sessions[sid]; s != nil {
		s.PaneID, s.TabID = pane, tab
		e.save(s)
	}
}

// makeRoom parks the idle session used longest ago when every pane is taken.
func (e *Engine) makeRoom(ctx context.Context, forSID string) error {
	for {
		e.mu.Lock()
		live := 0
		var oldest *Session
		for _, s := range e.sessions {
			if s.ID == forSID || s.PaneID == "" {
				continue
			}
			live++
			if s.activeJob() == nil && (oldest == nil || s.UsedAt.Before(oldest.UsedAt)) {
				oldest = s
			}
		}
		e.mu.Unlock()
		if live < e.cfg.MaxLive {
			return nil
		}
		if oldest == nil {
			return fmt.Errorf("all %d Codex panes are busy; wait for a job to finish", e.cfg.MaxLive)
		}
		e.park(ctx, oldest.ID)
	}
}

// park closes a session's tab. The conversation stays in Codex's own history
// and resumes the next time the session is used. It only ever closes a tab
// whose pane is still sitting in the session's own directory.
func (e *Engine) park(ctx context.Context, sid string) {
	e.mu.Lock()
	s := e.sessions[sid]
	if s == nil || s.PaneID == "" {
		e.mu.Unlock()
		return
	}
	pane, tab := s.PaneID, s.TabID
	e.mu.Unlock()
	if info, err := e.h.Pane(ctx, pane); err == nil && info.Cwd == e.sessionDir(sid) {
		if info.AgentSession.Value != "" {
			e.mu.Lock()
			s.CodexID = info.AgentSession.Value
			e.mu.Unlock()
		}
		if err := e.h.CloseTab(ctx, tab); err != nil {
			e.log.Warn("closing tab", "session", sid, "err", err)
		}
	}
	e.setPane(sid, "", "")
	e.log.Info("session parked", "session", sid)
}

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}

// collect lists the images Codex saved for a turn and makes their previews.
// When the turn's folder is empty it falls back to the files Codex's image
// tool wrote under its own home during the turn.
func (e *Engine) collect(sid string, turn int, codexID string, since time.Time) []Image {
	dir := e.turnDir(sid, turn)
	names := listImages(dir, time.Time{})
	if len(names) == 0 && codexID != "" && !since.IsZero() {
		src := filepath.Join(e.cfg.CodexHome, "generated_images", codexID)
		for i, name := range listImages(src, since.Add(-2*time.Second)) {
			dst := fmt.Sprintf("%02d%s", i+1, strings.ToLower(filepath.Ext(name)))
			if copyFile(filepath.Join(src, name), filepath.Join(dir, dst)) == nil {
				names = append(names, dst)
			}
		}
	}
	if len(names) > 16 {
		names = names[:16]
	}
	images := []Image{}
	for _, name := range names {
		path := filepath.Join(dir, name)
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		w, h, mime, err := describeImage(path)
		if err != nil {
			e.log.Warn("unreadable image", "path", path, "err", err)
			continue
		}
		img := Image{
			ID: fmt.Sprintf("%s-%d-%d", sid, turn, len(images)+1), File: name,
			MIME: mime, Width: w, Height: h, Bytes: st.Size(),
		}
		preview := strings.TrimSuffix(name, filepath.Ext(name)) + ".preview.jpg"
		if err := makePreview(path, filepath.Join(dir, preview)); err == nil {
			img.Preview = preview
		} else {
			e.log.Warn("preview", "path", path, "err", err)
		}
		images = append(images, img)
	}
	return images
}

func listImages(dir string, notBefore time.Time) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !imageExts[strings.ToLower(filepath.Ext(name))] || strings.Contains(name, ".preview.") || strings.Contains(name, ".thumb.") {
			continue
		}
		if !notBefore.IsZero() {
			if info, err := ent.Info(); err != nil || info.ModTime().Before(notBefore) {
				continue
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// lastReply reads Codex's closing message for the turn from the tail of its
// session log.
func (e *Engine) lastReply(codexID string, since time.Time) string {
	if codexID == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(e.cfg.CodexHome, "sessions", "*", "*", "*", "rollout-*-"+codexID+".jsonl"))
	if len(matches) == 0 {
		return ""
	}
	f, err := os.Open(matches[len(matches)-1])
	if err != nil {
		return ""
	}
	defer f.Close()
	const tail = 1 << 20
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		_, _ = f.Seek(-tail, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"task_complete"`)) {
			continue
		}
		var rec struct {
			Payload struct {
				Type        string  `json:"type"`
				Message     string  `json:"last_agent_message"`
				CompletedAt float64 `json:"completed_at"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &rec) != nil || rec.Payload.Type != "task_complete" {
			continue
		}
		if !since.IsZero() && rec.Payload.CompletedAt > 0 && int64(rec.Payload.CompletedAt) < since.Unix() {
			return ""
		}
		return clip(rec.Payload.Message, 2000)
	}
	return ""
}

// Wait returns the job once it ends or after d, whichever comes first.
func (e *Engine) Wait(ctx context.Context, jid string, d time.Duration) (*JobView, error) {
	e.mu.Lock()
	job := e.job(jid)
	if job == nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("no job %q", jid)
	}
	ch := e.done[jid]
	e.mu.Unlock()
	if ch != nil && d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.jobView(job), nil
}

// Cancel interrupts a job. The job ends as cancelled once Codex has stopped.
func (e *Engine) Cancel(ctx context.Context, jid string) (*JobView, error) {
	e.mu.Lock()
	job := e.job(jid)
	if job == nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("no job %q", jid)
	}
	if job.terminal() {
		defer e.mu.Unlock()
		return e.jobView(job), nil
	}
	job.cancel = true
	running := job.State == StateRunning
	pane := e.sessions[job.SessionID].PaneID
	e.mu.Unlock()
	if running && pane != "" {
		if err := e.h.SendKeys(ctx, pane, "esc"); err != nil {
			return nil, err
		}
	}
	return e.Wait(ctx, jid, 10*time.Second)
}

// CloseSession ends a session: its pane closes and it takes no more turns.
// Its images stay unless deleteFiles is set.
func (e *Engine) CloseSession(ctx context.Context, sid string, deleteFiles bool) error {
	e.mu.Lock()
	s := e.sessions[sid]
	if s == nil {
		e.mu.Unlock()
		return fmt.Errorf("no session %q", sid)
	}
	if a := s.activeJob(); a != nil {
		e.mu.Unlock()
		return fmt.Errorf("job %s is still running; cancel it first", a.ID)
	}
	e.mu.Unlock()

	e.startMu.Lock()
	e.park(ctx, sid)
	e.startMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	s.Closed = true
	if deleteFiles {
		delete(e.sessions, sid)
		return os.RemoveAll(e.sessionDir(sid))
	}
	e.save(s)
	return nil
}

// Recover runs once at start: a job that was running when the server stopped
// is followed to its end, since Codex kept working in its pane meanwhile.
func (e *Engine) Recover() {
	e.mu.Lock()
	type pending struct{ sid, jid, pane string }
	var todo []pending
	for _, s := range e.sessions {
		for _, j := range s.Jobs {
			switch j.State {
			case StateQueued:
				j.State, j.Error, j.FinishedAt = StateFailed, "The server restarted before this job was sent to Codex.", time.Now()
				e.save(s)
			case StateRunning:
				e.done[j.ID] = make(chan struct{})
				todo = append(todo, pending{s.ID, j.ID, s.PaneID})
			}
		}
	}
	e.mu.Unlock()
	for _, p := range todo {
		go func() {
			ctx := context.Background()
			var info *AgentInfo
			var err error
			if p.pane != "" {
				if cur, perr := e.h.Pane(ctx, p.pane); perr == nil && cur.Agent == "codex" {
					info, err = e.h.Wait(ctx, p.pane, e.cfg.JobTimeout)
				}
			}
			e.settle(ctx, p.sid, p.jid, p.pane, info, err)
		}()
	}
}

// Reap parks sessions nobody has used for IdleTTL, until ctx ends.
func (e *Engine) Reap(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		e.mu.Lock()
		var idle []string
		for _, s := range e.sessions {
			if s.PaneID != "" && s.activeJob() == nil && time.Since(s.UsedAt) > e.cfg.IdleTTL {
				idle = append(idle, s.ID)
			}
		}
		e.mu.Unlock()
		for _, sid := range idle {
			e.startMu.Lock()
			e.park(ctx, sid)
			e.startMu.Unlock()
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
