package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// streamCLI runs one turn of an engine's CLI in dir and hands each line of its
// JSON event stream to event, in order. An error from event stops the CLI and
// is returned. The CLI runs in its own process group, so cancelling ctx stops
// whatever it started too.
func streamCLI(ctx context.Context, name, bin, dir string, args []string, event func([]byte) error) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var problem error
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for lines.Scan() {
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		if problem = event(line); problem != nil {
			_ = cmd.Cancel()
			break
		}
	}
	if problem == nil && lines.Err() != nil {
		problem = fmt.Errorf("reading %s events: %w", name, lines.Err())
		_ = cmd.Cancel()
	}
	if err := cmd.Wait(); err != nil && problem == nil {
		problem = fmt.Errorf("%s: %w: %s", name, err, clip(stderr.String(), 1000))
	}
	return problem
}
