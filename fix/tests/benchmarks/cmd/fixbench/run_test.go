package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// agentEnv makes the test binary an agent, which says READY, then exits with
// status 3 if it is "exit", or once its stdin is closed.
const agentEnv = "FIXBENCH_TEST_AGENT"

func TestMain(m *testing.M) {
	if mode := os.Getenv(agentEnv); mode != "" {
		fmt.Println("READY")
		if mode == "exit" {
			os.Exit(3)
		}
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startAgent starts the test binary as an agent, and waits for it to run.
func startAgent(t *testing.T, ctx context.Context, mode string) *proc {
	t.Helper()
	t.Setenv(agentEnv, mode)
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, err := start(ctx, &impl{name: "test", path: path}, "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.kill)
	if _, err := p.expect(ctx, "READY"); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestMaxRSS checks that an agent's maximum resident set size is its own,
// not the driver's, which a child's ru_maxrss starts from on Linux.
func TestMaxRSS(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	const size = 128 << 20
	driver := make([]byte, size)
	for i := range driver {
		driver[i] = 1
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := startAgent(t, ctx, "wait")
	if err := p.stop(ctx); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(driver)
	// A Go process takes megabytes: fewer would be KiB taken for bytes.
	if got := p.maxRSS(); got < 1<<20 || got >= size/2 {
		t.Errorf("maxRSS = %d bytes, want the agent's own, some MiB, less than the driver's %d", got, size)
	}
}

// An agent which exited has no VmHWM: stop reports how it exited.
func TestStop_Exited(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := startAgent(t, ctx, "exit")
	if runtime.GOOS == "linux" {
		for ctx.Err() == nil {
			if _, err := readHWM(p.cmd.Process.Pid); err != nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := p.stop(ctx); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("stop = %v, want exit status 3", err)
	}
}

func TestParseHWM(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   int64 // 0 for an error
	}{
		{"Name:\tfix2\nVmPeak:\t  9000 kB\nVmHWM:\t   81920 kB\nVmRSS:\t 100 kB\n", 81920 << 10},
		{"Name:\tfix2\nState:\tZ (zombie)\n", 0},
		{"VmHWM:\t many kB\n", 0},
		{"", 0},
	} {
		if got, err := parseHWM(tc.status); got != tc.want || (err == nil) != (tc.want != 0) {
			t.Errorf("parseHWM(%q) = %d, %v, want %d", tc.status, got, err, tc.want)
		}
	}
}
