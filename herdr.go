package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Herdr drives the herdr CLI. Every call is one short-lived process that
// talks to the running herdr server over its socket; nothing here keeps a
// connection open, so a herdr restart costs at most the call in flight.
type Herdr struct {
	Bin string
}

// HerdrError is herdr's own error, e.g. agent_not_found or agent_prompt_stalled.
type HerdrError struct {
	Code    string
	Message string
}

func (e *HerdrError) Error() string { return "herdr: " + e.Code + ": " + e.Message }

func herdrCode(err error) string {
	var he *HerdrError
	if errors.As(err, &he) {
		return he.Code
	}
	return ""
}

// AgentInfo is the part of herdr's agent and pane records darkroom reads.
type AgentInfo struct {
	Agent        string `json:"agent"`
	Status       string `json:"agent_status"`
	Cwd          string `json:"cwd"`
	PaneID       string `json:"pane_id"`
	TabID        string `json:"tab_id"`
	WorkspaceID  string `json:"workspace_id"`
	AgentSession struct {
		Value string `json:"value"`
	} `json:"agent_session"`
}

func (h *Herdr) run(ctx context.Context, timeout time.Duration, args ...string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.Bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		var env struct {
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		for _, b := range [][]byte{stderr.Bytes(), stdout.Bytes()} {
			if json.Unmarshal(bytes.TrimSpace(b), &env) == nil && env.Error != nil {
				return nil, &HerdrError{Code: env.Error.Code, Message: env.Error.Message}
			}
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("herdr %s: %w", args[0], ctx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("herdr %s %s: %v: %s", args[0], args[1], err, msg)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		// Plain-text commands (pane read) are handled by runText.
		return nil, fmt.Errorf("herdr %s %s: unreadable reply", args[0], args[1])
	}
	return env.Result, nil
}

func (h *Herdr) runText(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, h.Bin, args...).Output()
	return string(out), err
}

const herdrQuick = 15 * time.Second

// FindWorkspace returns the id of the workspace with this label, or "".
func (h *Herdr) FindWorkspace(ctx context.Context, label string) (string, error) {
	res, err := h.run(ctx, herdrQuick, "workspace", "list")
	if err != nil {
		return "", err
	}
	var out struct {
		Workspaces []struct {
			ID    string `json:"workspace_id"`
			Label string `json:"label"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	for _, w := range out.Workspaces {
		if w.Label == label {
			return w.ID, nil
		}
	}
	return "", nil
}

type created struct {
	RootPane struct {
		PaneID string `json:"pane_id"`
		TabID  string `json:"tab_id"`
	} `json:"root_pane"`
}

// NewTab opens a shell tab in the labelled workspace (creating the workspace
// when it does not exist) with cwd as its directory, and returns its pane.
func (h *Herdr) NewTab(ctx context.Context, workspace, cwd, label string) (paneID, tabID string, err error) {
	ws, err := h.FindWorkspace(ctx, workspace)
	if err != nil {
		return "", "", err
	}
	var res json.RawMessage
	if ws == "" {
		res, err = h.run(ctx, herdrQuick, "workspace", "create", "--cwd", cwd, "--label", workspace, "--no-focus")
	} else {
		res, err = h.run(ctx, herdrQuick, "tab", "create", "--workspace", ws, "--cwd", cwd, "--label", label, "--no-focus")
	}
	if err != nil {
		return "", "", err
	}
	var c created
	if err := json.Unmarshal(res, &c); err != nil || c.RootPane.PaneID == "" {
		return "", "", errors.New("herdr: no pane in the create reply")
	}
	if ws == "" {
		_, _ = h.run(ctx, herdrQuick, "tab", "rename", c.RootPane.TabID, label)
	}
	return c.RootPane.PaneID, c.RootPane.TabID, nil
}

// StartAgent starts codex in a shell pane and returns once it takes input.
func (h *Herdr) StartAgent(ctx context.Context, name, pane string, codexArgs []string) (*AgentInfo, error) {
	args := append([]string{"agent", "start", name, "--kind", "codex", "--pane", pane, "--timeout", "90000", "--"}, codexArgs...)
	res, err := h.run(ctx, 100*time.Second, args...)
	if err != nil {
		return nil, err
	}
	return parseAgent(res)
}

func parseAgent(res json.RawMessage) (*AgentInfo, error) {
	var out struct {
		Agent *AgentInfo `json:"agent"`
		Pane  *AgentInfo `json:"pane"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	if out.Agent != nil {
		return out.Agent, nil
	}
	if out.Pane != nil {
		return out.Pane, nil
	}
	return nil, errors.New("herdr: no agent in the reply")
}

// Pane reports what occupies a pane. A missing pane is a HerdrError.
func (h *Herdr) Pane(ctx context.Context, pane string) (*AgentInfo, error) {
	res, err := h.run(ctx, herdrQuick, "pane", "get", pane)
	if err != nil {
		return nil, err
	}
	return parseAgent(res)
}

// Prompt submits one line to the agent and waits until it settles (idle, done
// or blocked) or the timeout passes.
func (h *Herdr) Prompt(ctx context.Context, pane, text string, timeout time.Duration) (*AgentInfo, error) {
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	res, err := h.run(ctx, timeout+20*time.Second, "agent", "prompt", pane, text, "--wait", "--timeout", ms)
	if err != nil {
		return nil, err
	}
	return parseAgent(res)
}

// Wait waits for an agent that is already working to settle.
func (h *Herdr) Wait(ctx context.Context, pane string, timeout time.Duration) (*AgentInfo, error) {
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	res, err := h.run(ctx, timeout+20*time.Second, "agent", "wait", pane, "--timeout", ms)
	if err != nil {
		return nil, err
	}
	return parseAgent(res)
}

func (h *Herdr) SendKeys(ctx context.Context, pane string, keys ...string) error {
	_, err := h.run(ctx, herdrQuick, append([]string{"agent", "send-keys", pane}, keys...)...)
	return err
}

// Screen returns the last rows of the pane's visible screen, trimmed.
func (h *Herdr) Screen(ctx context.Context, pane string, rows int) string {
	out, err := h.runText(ctx, herdrQuick, "pane", "read", pane, "--source", "visible")
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > rows {
		lines = lines[len(lines)-rows:]
	}
	return strings.Join(lines, "\n")
}

func (h *Herdr) CloseTab(ctx context.Context, tab string) error {
	_, err := h.run(ctx, herdrQuick, "tab", "close", tab)
	return err
}
