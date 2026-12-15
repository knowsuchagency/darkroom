package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
)

type codexEvent struct {
	Type   string `json:"type"`
	Thread string `json:"thread_id"`
	Item   struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Message string `json:"message"`
	Error   struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (e *Engine) codexArgs(thread, brief string) []string {
	args := []string{"exec"}
	if thread != "" {
		args = append(args, "resume")
	}
	// Nobody is there to approve anything, so a refused command goes back to
	// the model. The session folder is not a git repository.
	args = append(args, "--json", "--skip-git-repo-check", "-c", `approval_policy="never"`)
	if e.cfg.CodexSandbox == "none" {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	} else {
		args = append(args, "-c", fmt.Sprintf("sandbox_mode=%q", e.cfg.CodexSandbox))
	}
	if e.cfg.CodexModel != "" {
		args = append(args, "-m", e.cfg.CodexModel)
	}
	if e.cfg.CodexEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", e.cfg.CodexEffort))
	}
	if thread != "" {
		args = append(args, thread)
	}
	return append(args, brief)
}

// codex runs one turn with `codex exec`, resuming the session's thread when it
// has one. Codex's image tool saves what it makes under
// $CODEX_HOME/generated_images/<thread>/, which is where the images come from;
// like agy, only the thread id from the CLI's own event is trusted for that.
func (e *Engine) codex(ctx context.Context, s *Session, j *Job, brief string) (string, error) {
	e.mu.Lock()
	thread := s.CodexThread
	e.mu.Unlock()
	var reply, failure string
	completed := false
	problem := streamCLI(ctx, "codex", e.cfg.CodexBin, e.sessionDir(s.ID), e.codexArgs(thread, brief), func(line []byte) error {
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil {
			return nil
		}
		switch ev.Type {
		case "thread.started":
			if !conversationID.MatchString(ev.Thread) || (thread != "" && ev.Thread != thread) {
				return errors.New("codex returned an unexpected thread ID")
			}
			thread = ev.Thread
			e.mu.Lock()
			s.CodexThread = thread
			e.save(s)
			e.mu.Unlock()
		case "item.started", "item.updated":
			e.mu.Lock()
			j.progress = "working: " + ev.Item.Type
			e.mu.Unlock()
		case "item.completed":
			if ev.Item.Type == "agent_message" {
				reply = ev.Item.Text
			}
			e.mu.Lock()
			j.progress = "done: " + ev.Item.Type
			e.mu.Unlock()
		case "turn.completed":
			completed = true
		case "turn.failed":
			failure = cmp.Or(ev.Error.Message, "turn failed")
		case "error":
			failure = cmp.Or(ev.Message, "error")
		}
		return nil
	})
	// Codex's own account of a failed turn says more than its exit status.
	switch {
	case !completed && failure != "":
		problem = fmt.Errorf("codex: %s", clip(failure, 1000))
	case !completed && problem == nil:
		problem = errors.New("codex ended without completing the turn")
	}
	if conversationID.MatchString(thread) {
		if err := e.importNew(filepath.Join(e.cfg.CodexHome, "generated_images", thread), s, j); err != nil {
			problem = err
		}
	}
	return clip(reply, 2000), problem
}
