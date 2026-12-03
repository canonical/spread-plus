package spread

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/context"
)

func TestAdhocAllocateStopsLocalScriptOnContextCancellation(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	backend := &Backend{
		Name:        "adhoc",
		Allocate:    fmt.Sprintf("echo $$ > %q\nwhile :; do sleep 0.05; done", pidFile),
		WarnTimeout: Timeout{Duration: time.Hour},
		KillTimeout: Timeout{Duration: time.Hour},
	}
	provider := &adhocProvider{
		project: &Project{Path: dir},
		backend: backend,
		options: &Options{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := provider.Allocate(ctx, &System{Name: "test"})
		done <- err
	}()

	var pid int
	deadline := time.After(time.Second)
	for pid == 0 {
		select {
		case err := <-done:
			t.Fatalf("allocation stopped before cancellation: %v", err)
		case <-deadline:
			t.Fatal("allocation script did not start")
		case <-time.After(10 * time.Millisecond):
			data, err := os.ReadFile(pidFile)
			if err == nil {
				pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
				if err != nil {
					t.Fatalf("invalid allocation script PID: %v", err)
				}
			}
		}
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected interrupted allocation to return an error")
		}
	case <-time.After(time.Second):
		t.Fatal("allocation script did not stop promptly")
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("allocation script process %d still exists: %v", pid, err)
	}
}

func TestAdhocAllocateRollsBackWithUncancelledContext(t *testing.T) {
	// Once allocation has produced a server, cancellation must not prevent the
	// rollback discard script from completing and deleting that server.
	dir := t.TempDir()
	allocatePIDFile := filepath.Join(dir, "allocate-pid")
	discardedFile := filepath.Join(dir, "discarded")
	backend := &Backend{
		Name:        "adhoc",
		Allocate:    fmt.Sprintf("echo $$ > %q\nADDRESS 127.0.0.1:1", allocatePIDFile),
		Discard:     fmt.Sprintf("sleep 0.1\ntouch %q", discardedFile),
		WarnTimeout: Timeout{Duration: time.Hour},
		KillTimeout: Timeout{Duration: time.Hour},
	}
	provider := &adhocProvider{
		project: &Project{Path: dir},
		backend: backend,
		options: &Options{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := provider.Allocate(ctx, &System{Name: "test"})
		done <- err
	}()

	var allocatePID int
	deadline := time.After(time.Second)
	for allocatePID == 0 {
		select {
		case err := <-done:
			t.Fatalf("allocation stopped before cancellation: %v", err)
		case <-deadline:
			t.Fatal("allocation script did not start")
		case <-time.After(10 * time.Millisecond):
			data, err := os.ReadFile(allocatePIDFile)
			if err == nil {
				allocatePID, err = strconv.Atoi(strings.TrimSpace(string(data)))
				if err != nil {
					t.Fatalf("invalid allocation script PID: %v", err)
				}
			}
		}
	}
	for syscall.Kill(allocatePID, 0) == nil {
		select {
		case err := <-done:
			t.Fatalf("allocation stopped before cancellation: %v", err)
		case <-deadline:
			t.Fatal("allocation script did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected canceled allocation to return an error")
		}
	case <-time.After(time.Second):
		t.Fatal("allocation rollback did not finish promptly")
	}
	if _, err := os.Stat(discardedFile); err != nil {
		t.Fatalf("discard script did not complete: %v", err)
	}
}
