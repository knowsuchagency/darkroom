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

// HC drives herdr-core through its CLI, hc. Every call is one short-lived
// process that talks to the running core over its socket; nothing here keeps
// a connection open, so a core restart costs at most the call in flight, and
// the terminals themselves outlive the core.
type HC struct {
	Bin string
}

// HCError is hc's own error, e.g. not_found or blocked.
type HCError struct {
	Kind    string
	Message string
}

func (e *HCError) Error() string { return "hc: " + e.Kind + ": " + e.Message }

func hcKind(err error) string {
	var he *HCError
	if errors.As(err, &he) {
		return he.Kind
	}
	return ""
}

// Status is the program's own word for what it is doing (OSC 7501): idle,
// working, done, blocked or error. Codex reports it without any setup.
type Status struct {
	State string `json:"state"`
	App   string `json:"app"`
}

// Terminal is the part of hc's terminal record darkroom reads.
type Terminal struct {
	Address    string            `json:"address"`
	State      string            `json:"state"` // live or finished
	Cwd        string            `json:"cwd"`
	Labels     map[string]string `json:"labels"`
	Status     *Status           `json:"status"`
	Foreground *struct {
		Name string `json:"name"`
	} `json:"foreground"`
}

// Running reports whether Codex is still the program in the terminal.
func (t *Terminal) Running() bool {
	return t.State == "live" && t.Foreground != nil && t.Foreground.Name == "codex"
}

// Turn is how a wait ended: reason status (Status says which), exit, timeout
// (still working) or not_started.
type Turn struct {
	Ended  bool   `json:"ended"`
	Reason string `json:"reason"`
	Status string `json:"status"`
}

func (h *HC) run(ctx context.Context, timeout time.Duration, out any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// --json goes right after the subcommand: anything after `run`'s program
	// is that program's own arguments.
	full := append([]string{args[0], "--json"}, args[1:]...)
	cmd := exec.CommandContext(ctx, h.Bin, full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var env struct {
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &env) == nil && env.Error != nil {
		return &HCError{Kind: env.Error.Kind, Message: env.Error.Message}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("hc %s: %w", args[0], ctx.Err())
	}
	// A wait that checks in exits non-zero but still prints its result, so
	// the reply decides, not the exit code.
	if out != nil && json.Unmarshal(stdout.Bytes(), out) == nil {
		return nil
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("hc %s: %v: %s", args[0], err, msg)
	}
	if out != nil {
		return fmt.Errorf("hc %s: unreadable reply", args[0])
	}
	return nil
}

const hcQuick = 15 * time.Second

func secs(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) }

// Start runs codex in a new terminal in dir and returns once it takes input.
// The terminal has no parent, so it lives until darkroom ends it.
func (h *HC) Start(ctx context.Context, name, dir string, labels map[string]string, codexArgs []string) (*Terminal, error) {
	args := []string{"run", "--bg", "--no-parent", "--no-notify", "--name", name, "--cwd", dir}
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	args = append(args, "codex")
	var t Terminal
	if err := h.run(ctx, hcQuick, &t, append(args, codexArgs...)...); err != nil {
		return nil, err
	}
	turn, err := h.Wait(ctx, t.Address, 90*time.Second)
	switch {
	case err != nil:
		return &t, err
	case turn.Reason == "exit":
		return &t, errors.New("codex exited while starting")
	case !turn.Ended:
		return &t, errors.New("codex did not get ready within 90s")
	case turn.Status != "idle" && turn.Status != "done":
		return &t, fmt.Errorf("codex started %s, not idle", turn.Status)
	}
	return &t, nil
}

// Get reports a terminal. A missing one is an HCError of kind not_found.
func (h *HC) Get(ctx context.Context, t string) (*Terminal, error) {
	var out Terminal
	if err := h.run(ctx, hcQuick, &out, "get", t); err != nil {
		return nil, err
	}
	return &out, nil
}

// Prompt types one line into Codex and waits until that turn ends or the
// timeout passes.
func (h *HC) Prompt(ctx context.Context, t, text string, timeout time.Duration) (*Turn, error) {
	var out struct {
		Wait *Turn `json:"wait"`
	}
	if err := h.run(ctx, timeout+20*time.Second, &out, "send", "--wait", "--timeout", secs(timeout), t, text); err != nil {
		return nil, err
	}
	if out.Wait == nil {
		return nil, errors.New("hc send: no wait in the reply")
	}
	return out.Wait, nil
}

// Wait waits for Codex to stop working, or for the timeout.
func (h *HC) Wait(ctx context.Context, t string, timeout time.Duration) (*Turn, error) {
	var out Turn
	if err := h.run(ctx, timeout+20*time.Second, &out, "wait", "--timeout", secs(timeout), t); err != nil {
		return nil, err
	}
	return &out, nil
}

// Interrupt presses Codex's stop key (esc) and ends its current turn.
func (h *HC) Interrupt(ctx context.Context, t string) error {
	return h.run(ctx, hcQuick, nil, "interrupt", t)
}

// Screen returns the last rows of the terminal's screen, trimmed.
func (h *HC) Screen(ctx context.Context, t string, rows int) string {
	ctx, cancel := context.WithTimeout(ctx, hcQuick)
	defer cancel()
	out, err := exec.CommandContext(ctx, h.Bin, "read", t).Output()
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > rows {
		lines = lines[len(lines)-rows:]
	}
	return strings.Join(lines, "\n")
}

// Close ends the terminal's program and removes the terminal.
func (h *HC) Close(ctx context.Context, t string) error {
	if err := h.run(ctx, hcQuick, nil, "kill", t); err != nil {
		switch hcKind(err) {
		case "finished":
		case "not_found":
			return nil
		default:
			return err
		}
	}
	if err := h.run(ctx, hcQuick, nil, "rm", t); err != nil && hcKind(err) != "not_found" {
		return err
	}
	return nil
}
