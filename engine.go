package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Config struct {
	DataDir    string
	PublicURL  string
	MaxLive    int
	JobTimeout time.Duration
	AgyBin     string
	AgyModel   string
	AgyEffort  string
	BrainDir   string
}

// Engine owns the session directories and one short-lived agy process per active turn.
type Engine struct {
	cfg      Config
	log      *slog.Logger
	mu       sync.Mutex
	sessions map[string]*Session
	done     map[string]chan struct{}
}

func NewEngine(cfg Config, log *slog.Logger) (*Engine, error) {
	e := &Engine{cfg: cfg, log: log, sessions: map[string]*Session{}, done: map[string]chan struct{}{}}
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
	case req.Size != "" && !validSize(req.Size):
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
	if len(e.done) >= e.cfg.MaxLive {
		e.mu.Unlock()
		return nil, fmt.Errorf("all %d Antigravity workers are busy; wait for a job to finish", e.cfg.MaxLive)
	}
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
			close(e.done[job.ID])
			delete(e.done, job.ID)
			e.mu.Unlock()
			_ = os.RemoveAll(e.sessionDir(sid))
		} else {
			e.mu.Unlock()
			e.finish(sid, job.ID, StateFailed, err.Error(), "", nil)
		}
		return nil, err
	}
	brief := e.brief(sid, job, paths)
	if err := os.WriteFile(filepath.Join(dir, "BRIEF.md"), []byte(brief), 0o600); err != nil {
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
		fmt.Fprintf(&b, "- Exactly %s pixels. Generate at the nearest shape; Darkroom handles final sizing.\n", job.Size)
	}
	if len(refs) > 0 {
		b.WriteString("\n## Reference images\n\nPass these absolute paths as image inputs to the native image tool, not just text descriptions.\n\n")
		for _, r := range refs {
			fmt.Fprintf(&b, "- %s (%s)\n", r.Path, r.Label)
		}
	}
	fmt.Fprintf(&b, `
## Rules

- Use Antigravity's native generate_image tool (via image-generator if needed). Raster only:
  never write code, SVG or scripts. Do not run commands, copy files or use external services.
- For edits, pass the original file to the image tool and preserve everything not requested to change.
  Earlier briefs and full-size results are in %s, one numbered folder per turn.
- Leave results in the native artifact directory. Reply with each generated filename and a short description.
  If unable to generate, say why in one or two sentences.
`, filepath.Join(e.sessionDir(sid), "turns"))
	return b.String()
}

func (e *Engine) run(sid, jid, brief string) {
	ctx, cancel := context.WithTimeout(context.Background(), e.cfg.JobTimeout)
	defer cancel()
	e.mu.Lock()
	s, job := e.sessions[sid], e.job(jid)
	if job.cancel {
		e.mu.Unlock()
		e.finish(sid, jid, StateCancelled, "", "", nil)
		return
	}
	job.stop = cancel
	job.State, job.StartedAt = StateRunning, time.Now()
	id := s.Conversation
	e.save(s)
	e.mu.Unlock()

	reply, err := e.antigravity(ctx, s, job, id, brief)
	images := e.collect(sid, job.Turn)
	state, problem := StateDone, ""
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		state, problem = StateFailed, fmt.Sprintf("Antigravity timed out after %s", e.cfg.JobTimeout)
	case err != nil:
		state, problem = StateFailed, err.Error()
	case len(images) == 0:
		state, problem = StateFailed, "Antigravity finished without generating an image."
	case len(images) < job.Count:
		problem = fmt.Sprintf("Antigravity generated %d of %d requested images.", len(images), job.Count)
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
	job.stop = nil
	if job.cancel {
		state, problem = StateCancelled, ""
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

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}

func (e *Engine) collect(sid string, turn int) []Image {
	dir := e.turnDir(sid, turn)
	names := listImages(dir, time.Time{})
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
		if !ent.Type().IsRegular() || !imageExts[strings.ToLower(filepath.Ext(name))] || strings.Contains(name, ".preview.") || strings.Contains(name, ".thumb.") {
			continue
		}
		if !notBefore.IsZero() {
			if info, err := ent.Info(); err != nil || info.ModTime().Before(notBefore) {
				continue
			}
		}
		names = append(names, name)
	}
	return names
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

// Cancel interrupts only this turn's agy process.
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
	if job.stop != nil {
		job.stop()
	}
	e.mu.Unlock()
	return e.Wait(ctx, jid, 10*time.Second)
}

// CloseSession ends a session so it takes no more turns.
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
	defer e.mu.Unlock()
	s.Closed = true
	if deleteFiles {
		delete(e.sessions, sid)
		return os.RemoveAll(e.sessionDir(sid))
	}
	e.save(s)
	return nil
}

// Recover runs before serving. Never re-submit an interrupted generation.
func (e *Engine) Recover() {
	for _, s := range e.sessions {
		if j := s.activeJob(); j != nil {
			images := e.collect(s.ID, j.Turn)
			e.finish(s.ID, j.ID, StateFailed, "Server restarted during generation.", "", images)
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
