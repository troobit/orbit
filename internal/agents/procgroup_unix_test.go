//go:build unix

package agents_test

import (
	"context"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/arjenschwarz/orbit/internal/agents"
)

func TestExecute_RunsInOwnProcessGroup(t *testing.T) {
	result := agents.Execute(context.Background(), agents.ExecuteConfig{
		CLIPath: "sh",
		Args:    []string{"-c", "ps -o pgid= -p $$"},
	})
	if result.Err != nil {
		t.Fatalf("Execute() error = %v", result.Err)
	}

	pgid, err := strconv.Atoi(strings.TrimSpace(string(result.Stdout)))
	if err != nil {
		t.Fatalf("parse pgid from %q: %v", result.Stdout, err)
	}
	if pgid == syscall.Getpgrp() {
		t.Errorf("agent shares Orbit's process group %d; a terminal Ctrl+C would reach it", pgid)
	}
}

func TestExecute_CancellationKillsDescendants(t *testing.T) {
	result := agents.Execute(context.Background(), agents.ExecuteConfig{
		CLIPath: "sh",
		Args:    []string{"-c", "sleep 60 >/dev/null 2>&1 & echo $!; wait"},
		Timeout: 300 * time.Millisecond,
	})
	if result.Err == nil {
		t.Fatal("expected the timeout to kill the command")
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(result.Stdout)))
	if err != nil {
		t.Fatalf("parse background pid from %q: %v", result.Stdout, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background process %d outlived the cancelled agent", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
