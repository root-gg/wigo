package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeProbe(t *testing.T, content string) string {
	t.Helper()

	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\n"+content), 0755); err != nil {
		t.Fatalf("Fail to write the probe : %s", err)
	}

	return probe
}

func processGone(pid int) bool {
	for attempt := 0; attempt < 100; attempt++ {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}

	return false
}

// A timeout has to stop the helpers the probe started, not only the probe.
func TestProbeTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	probe := writeProbe(t, "sleep 30 &\necho $! > "+pidFile+"\nsleep 30\n")

	started := time.Now()
	_, _, timedOut, _ := runProbeCommand(probe, time.Second)

	if !timedOut {
		t.Fatalf("Expected the probe to time out")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("runProbeCommand returned after %s, expected it to stop waiting", elapsed)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("Fail to read the helper pid : %s", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("Fail to parse the helper pid %q : %s", raw, err)
	}

	if !processGone(pid) {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("The helper %d is still running after the timeout", pid)
	}
}

// A helper that left the group and holds the pipes must not hold the run.
func TestProbeTimeoutDoesNotWaitOnEscapedHelper(t *testing.T) {
	probe := writeProbe(t, "setsid sleep 6 &\nsleep 30\n")

	started := time.Now()
	_, _, timedOut, _ := runProbeCommand(probe, time.Second)

	if !timedOut {
		t.Fatalf("Expected the probe to time out")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("runProbeCommand returned after %s, expected WaitDelay to bound it", elapsed)
	}
}

func TestProbeCommandKeepsOutputAndExitCode(t *testing.T) {
	probe := writeProbe(t, "echo out\necho err >&2\nexit 3\n")

	stdout, stderr, timedOut, err := runProbeCommand(probe, 5*time.Second)

	if timedOut {
		t.Fatalf("The probe did not time out")
	}
	if string(stdout) != "out\n" || string(stderr) != "err\n" {
		t.Errorf("Got stdout %q and stderr %q", stdout, stderr)
	}
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("Got %v, expected exit status 3", err)
	}
}
