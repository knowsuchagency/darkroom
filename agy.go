package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

var conversationID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type agyEvent struct {
	Event string `json:"event"`
	ID    string `json:"conversation_id"`
	Step  struct {
		Tool  string `json:"tool_name"`
		Type  string `json:"step_type"`
		State string `json:"state"`
	} `json:"step_update"`
	Result struct {
		Status   string          `json:"status"`
		Response string          `json:"response"`
		Error    json.RawMessage `json:"error"`
	} `json:"result"`
}

// Trust only the CLI's init event for artifact discovery, never paths in model prose.
func (e *Engine) antigravity(ctx context.Context, s *Session, j *Job, id, brief string) (string, error) {
	args := []string{"--sandbox", "--mode", "accept-edits", "--disable-slash-commands", "--output-format", "stream-json"}
	if id != "" {
		args = append(args, "--conversation", id)
	}
	if e.cfg.AgyModel != "" {
		args = append(args, "--model", e.cfg.AgyModel)
	}
	if e.cfg.AgyEffort != "" {
		args = append(args, "--effort", e.cfg.AgyEffort)
	}
	cmd := exec.CommandContext(ctx, e.cfg.AgyBin, append(args, "--print", brief)...)
	cmd.Dir = e.sessionDir(s.ID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	dec := json.NewDecoder(stdout)
	var result agyEvent
	var problem error
	for {
		var ev agyEvent
		if err := dec.Decode(&ev); err != nil {
			if !errors.Is(err, io.EOF) {
				problem = fmt.Errorf("reading agy events: %w", err)
				_ = cmd.Cancel()
			}
			break
		}
		switch ev.Event {
		case "init":
			if !conversationID.MatchString(ev.ID) || (id != "" && ev.ID != id) {
				problem = errors.New("agy returned an unexpected conversation ID")
				_ = cmd.Cancel()
				continue
			}
			id = ev.ID
			e.mu.Lock()
			s.Conversation = id
			e.save(s)
			e.mu.Unlock()
		case "step_update":
			step := ev.Step
			e.mu.Lock()
			j.progress = step.State + ": " + cmp.Or(step.Tool, step.Type)
			e.mu.Unlock()
		case "result":
			result = ev
		}
	}
	if err := cmd.Wait(); err != nil && problem == nil {
		problem = fmt.Errorf("agy: %w: %s", err, clip(stderr.String(), 1000))
	}
	if problem == nil && result.Result.Status != "SUCCESS" {
		problem = fmt.Errorf("agy did not complete successfully: %s %s", result.Result.Status, clip(string(result.Result.Error), 1000))
	}
	// A resumed conversation contains all earlier images too. Import only files
	// written during this turn, even on interruption or a partial failure.
	if conversationID.MatchString(id) {
		dir := filepath.Join(e.cfg.BrainDir, id)
		for i, name := range listImages(dir, j.StartedAt) {
			if i == j.Count {
				break
			}
			dst := filepath.Join(e.turnDir(s.ID, j.Turn), fmt.Sprintf("%02d.png", i+1))
			if err := savePNG(filepath.Join(dir, name), dst, j.Size); err != nil {
				problem = fmt.Errorf("saving %s: %w", name, err)
			}
		}
	}
	return clip(result.Result.Response, 2000), problem
}
