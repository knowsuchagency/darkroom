package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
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

// antigravity runs one turn with `agy --print`, resuming the session's
// conversation when it has one. Trust only the CLI's init event for artifact
// discovery, never paths in model prose.
func (e *Engine) antigravity(ctx context.Context, s *Session, j *Job, brief string) (string, error) {
	e.mu.Lock()
	id := s.Conversation
	e.mu.Unlock()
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
	var result agyEvent
	problem := streamCLI(ctx, "agy", e.cfg.AgyBin, e.sessionDir(s.ID), append(args, "--print", brief), func(line []byte) error {
		var ev agyEvent
		if json.Unmarshal(line, &ev) != nil {
			return nil
		}
		switch ev.Event {
		case "init":
			if !conversationID.MatchString(ev.ID) || (id != "" && ev.ID != id) {
				return errors.New("agy returned an unexpected conversation ID")
			}
			id = ev.ID
			e.mu.Lock()
			s.Conversation = id
			e.save(s)
			e.mu.Unlock()
		case "step_update":
			e.mu.Lock()
			j.progress = ev.Step.State + ": " + cmp.Or(ev.Step.Tool, ev.Step.Type)
			e.mu.Unlock()
		case "result":
			result = ev
		}
		return nil
	})
	if problem == nil && result.Result.Status != "SUCCESS" {
		problem = fmt.Errorf("agy did not complete successfully: %s %s", result.Result.Status, clip(string(result.Result.Error), 1000))
	}
	if conversationID.MatchString(id) {
		if err := e.importNew(filepath.Join(e.cfg.BrainDir, id), s, j); err != nil {
			problem = err
		}
	}
	return clip(result.Result.Response, 2000), problem
}
