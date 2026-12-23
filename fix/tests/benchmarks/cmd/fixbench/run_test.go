package main

import (
	"context"
	"runtime"
	"testing"
	"time"
)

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
	// cat, given its stdin as the role, exits as stop closes it.
	p, err := start(ctx, &impl{name: "cat", path: "/bin/cat"}, "-")
	if err != nil {
		t.Fatal(err)
	}
	defer p.kill()
	// Its echo tells that it runs, past execve.
	if err := p.say("READY"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.expect(ctx, "READY"); err != nil {
		t.Fatal(err)
	}
	if err := p.stop(ctx); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(driver)
	if got := p.maxRSS(); got <= 0 || got >= size/2 {
		t.Errorf("maxRSS of cat = %d bytes, want its own, less than the driver's %d", got, size)
	}
}
