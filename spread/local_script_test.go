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
)

func TestLocalScriptStopKillsProcess(t *testing.T) {
	// Local scripts run in their own process group so shutdown can terminate the
	// shell and every child it started, rather than leaving background work behind.
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	stop := make(chan struct{})
	stopped := false
	defer func() {
		if !stopped {
			close(stop)
		}
	}()

	script := fmt.Sprintf("echo $$ > %q\nwhile :; do sleep 0.05; done", pidFile)
	local := localScript{
		script: script,
		dir:    dir,
		env:    NewEnvironment(),
		mode:   traceOutput,
		stop:   stop,
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := local.run()
		done <- err
	}()

	var pid int
	deadline := time.After(time.Second)
	for pid == 0 {
		select {
		case <-deadline:
			t.Fatal("local script did not start")
		case <-time.After(10 * time.Millisecond):
			data, err := os.ReadFile(pidFile)
			if err == nil {
				pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
				if err != nil {
					t.Fatalf("invalid local script PID: %v", err)
				}
			}
		}
	}

	close(stop)
	stopped = true
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected interrupted script to return an error")
		}
	case <-time.After(time.Second):
		t.Fatal("local script did not stop promptly")
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("local script process %d still exists: %v", pid, err)
	}
}

func TestLocalScriptWaitDelayWithDetachedChild(t *testing.T) {
	// A detached descendant may inherit the output pipes without belonging to the
	// script's process group. WaitDelay must keep stop and kill-timeout handling
	// from blocking indefinitely while that descendant holds the pipes open.
	tests := []struct {
		name        string
		stop        bool
		killTimeout time.Duration
	}{
		{name: "stop", stop: true, killTimeout: time.Hour},
		{name: "kill timeout", killTimeout: 100 * time.Millisecond},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pid")
			releaseFile := filepath.Join(dir, "release")
			stop := make(chan struct{})
			stopClosed := false
			defer func() {
				if !stopClosed {
					close(stop)
				}
				if err := os.WriteFile(releaseFile, nil, 0600); err != nil {
					t.Errorf("cannot release detached child: %v", err)
				}
			}()

			script := fmt.Sprintf(
				"setsid -f sh -c 'echo $$ > %q; while [ ! -e %q ] && [ -d %q ]; do sleep 0.05; done' &\n"+
					"while [ ! -s %q ]; do sleep 0.01; done\n"+
					"while :; do sleep 0.05; done",
				pidFile, releaseFile, dir, pidFile,
			)
			local := localScript{
				script:      script,
				dir:         dir,
				env:         NewEnvironment(),
				warnTimeout: time.Hour,
				killTimeout: test.killTimeout,
				mode:        traceOutput,
				stop:        stop,
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := local.run()
				done <- err
			}()

			deadline := time.After(time.Second)
			for {
				if _, err := os.Stat(pidFile); err == nil {
					break
				} else if !os.IsNotExist(err) {
					t.Fatalf("cannot inspect detached child PID file: %v", err)
				}
				select {
				case <-deadline:
					t.Fatal("detached child did not start")
				case <-time.After(10 * time.Millisecond):
				}
			}

			if test.stop {
				close(stop)
				stopClosed = true
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected local script to return an error")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("local script waited for the detached child to close its output pipes")
			}
		})
	}
}
