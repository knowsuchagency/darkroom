package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed ui/app.html
var appHTML string

const uiMIME = "text/html;profile=mcp-app"

// inlineImages is how many of a job's images its result carries.
const inlineImages = 4

// defaultWait is how long a call holds for a job, in seconds. Hosted
// connectors give a tool call about a minute, so it stays well under that.
const defaultWait = 40

// uiURI carries a hash of the page, so a host that caches UI resources by URI
// picks up a new build.
var uiURI = func() string {
	sum := sha256.Sum256([]byte(appHTML))
	return "ui://darkroom/gallery-" + hex.EncodeToString(sum[:4]) + ".html"
}()

// Views: what tools and the HTTP API hand out. Callers hold e.mu.

type ImageView struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int64  `json:"bytes"`
	MIME   string `json:"mime"`
	URL    string `json:"url,omitempty"`
}

type JobView struct {
	JobID       string      `json:"job_id"`
	SessionID   string      `json:"session_id"`
	Engine      string      `json:"engine"`
	Turn        int         `json:"turn"`
	State       string      `json:"state"`
	Prompt      string      `json:"prompt"`
	Count       int         `json:"count"`
	AspectRatio string      `json:"aspect_ratio,omitempty"`
	Size        string      `json:"size,omitempty"`
	Images      []ImageView `json:"images"`
	Reply       string      `json:"reply,omitempty"`
	Error       string      `json:"error,omitempty"`
	Elapsed     int         `json:"elapsed_seconds"`
	CreatedAt   time.Time   `json:"created_at"`
}

type SessionView struct {
	SessionID  string    `json:"session_id"`
	Title      string    `json:"title"`
	Engine     string    `json:"engine"`
	Status     string    `json:"status"`
	Turns      int       `json:"turns"`
	Images     int       `json:"images"`
	ActiveJob  string    `json:"active_job,omitempty"`
	GalleryURL string    `json:"gallery_url,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UsedAt     time.Time `json:"used_at"`
	Screen     string    `json:"screen,omitempty"`
}

// GalleryView is what the UI renders: some jobs of one or more sessions.
type GalleryView struct {
	Title      string    `json:"title"`
	SessionID  string    `json:"session_id,omitempty"`
	GalleryURL string    `json:"gallery_url,omitempty"`
	Jobs       []JobView `json:"jobs"`
}

func (e *Engine) jobView(j *Job) *JobView {
	v := &JobView{
		JobID: j.ID, SessionID: j.SessionID, Engine: EngineAgy, Turn: j.Turn, State: j.State, Prompt: j.Prompt,
		Count: j.Count, AspectRatio: j.AspectRatio, Size: j.Size, Reply: j.Reply, Error: j.Error,
		CreatedAt: j.CreatedAt, Images: []ImageView{},
	}
	if s := e.sessions[j.SessionID]; s != nil {
		v.Engine = s.engine()
	}
	switch {
	case j.terminal() && !j.StartedAt.IsZero():
		v.Elapsed = int(j.FinishedAt.Sub(j.StartedAt).Seconds())
	case !j.terminal():
		v.Elapsed = int(time.Since(j.CreatedAt).Seconds())
	}
	for _, img := range j.Images {
		iv := ImageView{ID: img.ID, Width: img.Width, Height: img.Height, Bytes: img.Bytes, MIME: img.MIME}
		if e.cfg.PublicURL != "" {
			iv.URL = e.cfg.PublicURL + "/files/" + img.ID
		}
		v.Images = append(v.Images, iv)
	}
	return v
}

func (e *Engine) galleryURL(sid string) string {
	if e.cfg.PublicURL == "" {
		return ""
	}
	return e.cfg.PublicURL + "/s/" + sid
}

func (e *Engine) sessionView(s *Session) SessionView {
	v := SessionView{
		SessionID: s.ID, Title: s.Title, Engine: s.engine(), Status: s.status(), Turns: len(s.Jobs),
		GalleryURL: e.galleryURL(s.ID), CreatedAt: s.CreatedAt, UsedAt: s.UsedAt,
	}
	for _, j := range s.Jobs {
		v.Images += len(j.Images)
	}
	if a := s.activeJob(); a != nil {
		v.ActiveJob = a.ID
	}
	return v
}

// Gallery builds the view for a session, one job, or a set of image ids.
// With nothing named it shows the session used most recently.
func (e *Engine) Gallery(sid, jid string, imageIDs []string) (*GalleryView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	want := map[string]bool{}
	for _, id := range imageIDs {
		m := imageIDRe.FindStringSubmatch(id)
		if m == nil {
			return nil, fmt.Errorf("%q is not an image id", id)
		}
		want[id] = true
		if sid == "" {
			sid = m[1]
		}
	}
	if jid != "" {
		j := e.job(jid)
		if j == nil {
			return nil, fmt.Errorf("no job %q", jid)
		}
		return &GalleryView{Title: e.sessions[j.SessionID].Title, SessionID: j.SessionID,
			GalleryURL: e.galleryURL(j.SessionID), Jobs: []JobView{*e.jobView(j)}}, nil
	}
	if len(want) > 0 {
		g := &GalleryView{Title: "Selected images", Jobs: []JobView{}}
		seen := map[string]bool{}
		for _, id := range imageIDs {
			m := imageIDRe.FindStringSubmatch(id)
			j := e.job(m[1] + "-" + m[2])
			if j == nil || seen[j.ID] {
				continue
			}
			seen[j.ID] = true
			v := e.jobView(j)
			kept := v.Images[:0]
			for _, img := range v.Images {
				if want[img.ID] {
					kept = append(kept, img)
				}
			}
			v.Images, v.Count = kept, len(kept)
			if len(kept) > 0 {
				g.Jobs = append(g.Jobs, *v)
			}
		}
		if len(g.Jobs) == 0 {
			return nil, errors.New("none of those images exist")
		}
		return g, nil
	}
	var s *Session
	if sid != "" {
		if s = e.sessions[sid]; s == nil {
			return nil, fmt.Errorf("no session %q", sid)
		}
	} else {
		for _, c := range e.sessions {
			if s == nil || c.UsedAt.After(s.UsedAt) {
				s = c
			}
		}
		if s == nil {
			return nil, errors.New("there are no sessions yet")
		}
	}
	g := &GalleryView{Title: s.Title, SessionID: s.ID, GalleryURL: e.galleryURL(s.ID), Jobs: []JobView{}}
	for _, j := range s.Jobs {
		g.Jobs = append(g.Jobs, *e.jobView(j))
	}
	return g, nil
}

func (e *Engine) sessionTitle(sid string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.sessions[sid]; s != nil {
		return s.Title
	}
	return ""
}

func (e *Engine) Sessions(includeClosed bool) []SessionView {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []SessionView{}
	for _, s := range e.sessions {
		if s.Closed && !includeClosed {
			continue
		}
		out = append(out, e.sessionView(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UsedAt.After(out[j].UsedAt) })
	return out
}

// Text for the model.

func humanBytes(n int64) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)>>10)
}

func jobText(j *JobView, galleryURL string) string {
	var b strings.Builder
	switch j.State {
	case StateQueued, StateRunning:
		fmt.Fprintf(&b, "Job %s (session %s) is still generating, %ds so far. Call wait_for_job with job_id %q for the result; do not call generate_image again for the same request. A client that shows this tool's card sees it update by itself.\n",
			j.JobID, j.SessionID, j.Elapsed, j.JobID)
		return b.String()
	case StateDone:
		fmt.Fprintf(&b, "Job %s (session %s, %s) finished in %ds with %d image(s).\n", j.JobID, j.SessionID, engineLabel(j.Engine), j.Elapsed, len(j.Images))
	case StateCancelled:
		fmt.Fprintf(&b, "Job %s (session %s) was cancelled; %d image(s) were saved before it stopped.\n", j.JobID, j.SessionID, len(j.Images))
	default:
		fmt.Fprintf(&b, "Job %s (session %s) failed.\n", j.JobID, j.SessionID)
	}
	for _, img := range j.Images {
		fmt.Fprintf(&b, "- %s  %dx%d  %s  %s", img.ID, img.Width, img.Height, strings.TrimPrefix(img.MIME, "image/"), humanBytes(img.Bytes))
		if img.URL != "" {
			b.WriteString("  " + img.URL)
		}
		b.WriteString("\n")
	}
	if j.Error != "" {
		b.WriteString("Problem: " + j.Error + "\n")
	}
	if j.Reply != "" {
		b.WriteString(engineLabel(j.Engine) + " said: " + j.Reply + "\n")
	}
	if galleryURL != "" {
		b.WriteString("Gallery page: " + galleryURL + "\n")
	}
	fmt.Fprintf(&b, "To iterate, call generate_image with session_id %q and say what to change, naming images by id. get_image lets you look at one.\n", j.SessionID)
	return b.String()
}

func textResult(text string, structured any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: structured,
	}
}

func clampWait(v *int, def, limit int) time.Duration {
	n := def
	if v != nil {
		n = *v
	}
	return time.Duration(min(max(n, 0), limit)) * time.Second
}

// Tool inputs.

type generateIn struct {
	Prompt          string   `json:"prompt" jsonschema:"What to make, written as a brief for an image model: subject, style, composition, any exact text spelled out, and what must not appear. In an existing session, say what to change and name earlier images by id."`
	SessionID       string   `json:"session_id,omitempty" jsonschema:"Continue this session's conversation with its earlier turns and images. Leave out to start a new session."`
	Engine          string   `json:"engine,omitempty" jsonschema:"Image engine for a new session: agy (Antigravity, Google's image model) or codex (Codex, OpenAI's image model). They differ in style. Leave out for the server's default. A session keeps its engine, so leave this out with session_id."`
	Count           int      `json:"count,omitempty" jsonschema:"How many different takes to make, 1 to 8. Default 1."`
	AspectRatio     string   `json:"aspect_ratio,omitempty" jsonschema:"Shape, such as 1:1, 3:2, 16:9 or 9:16."`
	Size            string   `json:"size,omitempty" jsonschema:"Exact pixel size such as 1584x396, when the result must be exactly that."`
	ReferenceImages []string `json:"reference_images,omitempty" jsonschema:"Source images for native editing or visual references. Each is an image id from this server, an https URL, or a data: URI."`
	Title           string   `json:"title,omitempty" jsonschema:"Short name for a new session."`
	WaitSeconds     *int     `json:"wait_seconds,omitempty" jsonschema:"How long to wait for the result before returning the job still running. Default 40, at most 280. Hosted connectors cut a call off at about a minute, so leave the default there and follow with wait_for_job."`
	IncludeImages   *bool    `json:"include_images,omitempty" jsonschema:"Return the finished images themselves (768 px thumbnails, the first 4) with the result, so you can look at them at once; get_image gives a larger view. Default true."`
}

type waitIn struct {
	JobID         string `json:"job_id" jsonschema:"The job to wait for."`
	WaitSeconds   *int   `json:"wait_seconds,omitempty" jsonschema:"How long to wait. Default 40, at most 280; hosted connectors cut a call off at about a minute. 0 returns the current state at once."`
	IncludeImages *bool  `json:"include_images,omitempty" jsonschema:"Return the finished images themselves (768 px thumbnails, the first 4) with the result. Default true."`
}

type jobIn struct {
	JobID string `json:"job_id" jsonschema:"The job to cancel."`
}

type showIn struct {
	SessionID string   `json:"session_id,omitempty" jsonschema:"Show every turn of this session."`
	JobID     string   `json:"job_id,omitempty" jsonschema:"Show one job."`
	ImageIDs  []string `json:"image_ids,omitempty" jsonschema:"Show just these images, side by side."`
}

type imageIn struct {
	ImageID string `json:"image_id" jsonschema:"The image to return."`
	Variant string `json:"variant,omitempty" jsonschema:"preview (default): a JPEG up to 1536 px, right for looking at the image. full: the original file."`
}

type listIn struct {
	IncludeClosed bool `json:"include_closed,omitempty" jsonschema:"Also list closed sessions."`
}

type sessionIn struct {
	SessionID     string `json:"session_id" jsonschema:"The session."`
	IncludeScreen bool   `json:"include_screen,omitempty" jsonschema:"Also return the engine's current step while a job is running."`
}

type closeIn struct {
	SessionID   string `json:"session_id" jsonschema:"The session to close."`
	DeleteFiles bool   `json:"delete_files,omitempty" jsonschema:"Also delete every image and file of the session. Cannot be undone."`
}

const instructions = `darkroom makes and edits raster images with one of two engines: agy (Antigravity, Google's image model) or codex (Codex, OpenAI's image model). generate_image's engine picks one for a new session; leave it out for the server's default. Each session keeps its engine and resumes its own conversation. For native edits supply source images in reference_images or name an earlier image id in the prompt.

generate_image starts a job and returns it, finished or still running. While a job is running, call wait_for_job; never send the same request twice. Clients that render MCP Apps show a card with the images, which updates by itself.

To iterate, call generate_image again with the same session_id, say what to keep and what to change, and name earlier images by id. Start a new session (no session_id) for an unrelated subject. show_images puts existing images on screen side by side; get_image returns one for you to look at. A session that sits idle is parked and resumes by itself on its next use. close_session ends one.

Image ids look like k7f2q9xa-2-1: session, turn, image. Job ids look like k7f2q9xa-2.`

func boolPtr(b bool) *bool { return &b }

func newMCPServer(e *Engine, version string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "darkroom", Title: "Darkroom", Version: version},
		&mcp.ServerOptions{Instructions: instructions})

	uiMeta := mcp.Meta{"ui": map[string]any{"resourceUri": uiURI}, "ui/resourceUri": uiURI}

	srv.AddResource(&mcp.Resource{
		URI: uiURI, Name: "darkroom-gallery", Title: "Darkroom gallery", MIMEType: uiMIME,
		Description: "The card that shows generated images side by side.",
	}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: uiURI, MIMEType: uiMIME, Text: appHTML,
			Meta: mcp.Meta{"ui": map[string]any{"prefersBorder": true}},
		}}}, nil
	})

	// A finished job's result carries its images as well as their ids, so the
	// model can judge them without a second call and a client that draws
	// tool-result images shows them. Thumbnails, and at most inlineImages of them,
	// so the whole result stays a few hundred kilobytes.
	jobResult := func(j *JobView, withImages *bool) *mcp.CallToolResult {
		g := &GalleryView{Title: e.sessionTitle(j.SessionID), SessionID: j.SessionID, GalleryURL: e.galleryURL(j.SessionID), Jobs: []JobView{*j}}
		res := textResult(jobText(j, g.GalleryURL), g)
		if withImages != nil && !*withImages {
			return res
		}
		for i, img := range j.Images {
			if i == inlineImages {
				break
			}
			path, mime, err := e.ImagePath(img.ID, "thumb")
			if err != nil {
				continue
			}
			if data, err := os.ReadFile(path); err == nil && len(data) <= 512<<10 {
				res.Content = append(res.Content, &mcp.ImageContent{Data: data, MIMEType: mime})
			}
		}
		return res
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "generate_image",
		Title:       "Generate image",
		Description: "Generate or edit raster images with Antigravity or Codex (engine). Pass reference_images for native editing and session_id to iterate on earlier results. Set count for several takes. Returns the job with its images, or still running if it outlasts wait_seconds.",
		Meta:        uiMeta,
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in generateIn) (*mcp.CallToolResult, any, error) {
		j, err := e.Generate(ctx, GenerateRequest{
			SessionID: in.SessionID, Title: in.Title, Prompt: in.Prompt, Count: in.Count,
			AspectRatio: in.AspectRatio, Size: in.Size, References: in.ReferenceImages, Engine: in.Engine,
		})
		if err != nil {
			return nil, nil, err
		}
		if j, err = e.Wait(ctx, j.JobID, clampWait(in.WaitSeconds, defaultWait, 280)); err != nil {
			return nil, nil, err
		}
		return jobResult(j, in.IncludeImages), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait_for_job",
		Title:       "Wait for job",
		Description: "Wait for a generate_image job and return it with its images. Returns the job still running if it outlasts wait_seconds; call again.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in waitIn) (*mcp.CallToolResult, any, error) {
		j, err := e.Wait(ctx, in.JobID, clampWait(in.WaitSeconds, defaultWait, 280))
		if err != nil {
			return nil, nil, err
		}
		return jobResult(j, in.IncludeImages), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "cancel_job",
		Title:       "Cancel job",
		Description: "Interrupt a running job. Images already saved are kept, and the session stays usable.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobIn) (*mcp.CallToolResult, any, error) {
		j, err := e.Cancel(ctx, in.JobID)
		if err != nil {
			return nil, nil, err
		}
		return jobResult(j, boolPtr(false)), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "show_images",
		Title:       "Show images",
		Description: "Put existing images on screen side by side: a whole session, one job, or chosen image ids. With no arguments, shows the session used most recently.",
		Meta:        uiMeta,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in showIn) (*mcp.CallToolResult, any, error) {
		g, err := e.Gallery(in.SessionID, in.JobID, in.ImageIDs)
		if err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		n := 0
		for _, j := range g.Jobs {
			for _, img := range j.Images {
				fmt.Fprintf(&b, "- %s  %dx%d  turn %d\n", img.ID, img.Width, img.Height, j.Turn)
				n++
			}
		}
		head := fmt.Sprintf("Showing %d image(s) from %d job(s).", n, len(g.Jobs))
		if g.GalleryURL != "" {
			head += " Gallery page: " + g.GalleryURL
		}
		return textResult(head+"\n"+b.String(), g), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_image",
		Title:       "Get image",
		Description: "Return one image so you can look at it. Use it to check a result before reporting on it: read any text in the image letter by letter.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in imageIn) (*mcp.CallToolResult, any, error) {
		variant := in.Variant
		if variant == "" {
			variant = "preview"
		}
		if variant != "preview" && variant != "full" {
			return nil, nil, errors.New(`variant must be "preview" or "full"`)
		}
		path, mime, err := e.ImagePath(in.ImageID, variant)
		if err != nil {
			return nil, nil, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, nil, errors.New("the image file is missing")
		}
		if st.Size() > 12<<20 {
			return nil, nil, errors.New("the file is larger than 12 MB; ask for the preview")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: data, MIMEType: mime}}}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_sessions",
		Title:       "List sessions",
		Description: "List image sessions, most recently used first. Status is live (active job), parked (resumes on next use) or closed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
		list := e.Sessions(in.IncludeClosed)
		var b strings.Builder
		fmt.Fprintf(&b, "%d session(s).\n", len(list))
		for _, s := range list {
			fmt.Fprintf(&b, "- %s  %s  %s  %d turn(s), %d image(s)  %q", s.SessionID, s.Status, s.Engine, s.Turns, s.Images, s.Title)
			if s.ActiveJob != "" {
				b.WriteString("  running " + s.ActiveJob)
			}
			b.WriteString("\n")
		}
		return textResult(b.String(), map[string]any{"sessions": list}), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_session",
		Title:       "Get session",
		Description: "One session with every turn: prompts, states, image ids and replies.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
		g, err := e.Gallery(in.SessionID, "", nil)
		if err != nil {
			return nil, nil, err
		}
		e.mu.Lock()
		s := e.sessions[g.SessionID]
		if s == nil {
			e.mu.Unlock()
			return nil, nil, fmt.Errorf("no session %q", in.SessionID)
		}
		sv := e.sessionView(s)
		if j := s.activeJob(); in.IncludeScreen && j != nil {
			sv.Screen = j.progress
		}
		e.mu.Unlock()
		var b strings.Builder
		fmt.Fprintf(&b, "Session %s %q (%s): %s, %d turn(s), %d image(s).\n", sv.SessionID, sv.Title, engineLabel(sv.Engine), sv.Status, sv.Turns, sv.Images)
		for _, j := range g.Jobs {
			ids := make([]string, len(j.Images))
			for i, img := range j.Images {
				ids[i] = img.ID
			}
			fmt.Fprintf(&b, "Turn %d (%s, %s): %s\n  images: %s\n", j.Turn, j.JobID, j.State, clip(j.Prompt, 200), strings.Join(ids, ", "))
			if j.Error != "" {
				b.WriteString("  problem: " + clip(j.Error, 300) + "\n")
			}
		}
		if sv.Screen != "" {
			b.WriteString(engineLabel(sv.Engine) + ": " + sv.Screen + "\n")
		}
		return textResult(b.String(), map[string]any{"session": sv, "jobs": g.Jobs}), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "close_session",
		Title:       "Close session",
		Description: "End a session so it takes no more turns. Its images stay available unless delete_files is true, which removes them for good.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in closeIn) (*mcp.CallToolResult, any, error) {
		if err := e.CloseSession(ctx, in.SessionID, in.DeleteFiles); err != nil {
			return nil, nil, err
		}
		msg := "Session " + in.SessionID + " is closed; its images are kept."
		if in.DeleteFiles {
			msg = "Session " + in.SessionID + " is closed and its files are deleted."
		}
		return textResult(msg, nil), nil, nil
	})

	return srv
}
