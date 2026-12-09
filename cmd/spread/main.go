package main

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	mrand "math/rand"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/spread-plus/spread"
	"github.com/niemeyer/pretty"
)

var (
	version        = "dev"
	showVersion    = flag.Bool("version", false, "Show spread version")
	verbose        = flag.Bool("v", false, "Show detailed progress information")
	vverbose       = flag.Bool("vv", false, "Show debugging messages as well")
	list           = flag.Bool("list", false, "Just show list of jobs that would run")
	pass           = flag.String("pass", "", "Server password to use, defaults to random")
	reuse          = flag.Bool("reuse", false, "Keep servers running for reuse")
	reusePid       = flag.Int("reuse-pid", 0, "Reuse servers from crashed process")
	resend         = flag.Bool("resend", false, "Resend project content to reused servers")
	debug          = flag.Bool("debug", false, "Run shell after script errors")
	debugSocket    = flag.Bool("debug-socket", false, "Pause after task errors for socket-based debugging")
	noDebug        = flag.Bool("no-debug-output", false, "Debug output is saved to file")
	shell          = flag.Bool("shell", false, "Run shell instead of task scripts")
	shellBefore    = flag.Bool("shell-before", false, "Run shell before task scripts")
	shellAfter     = flag.Bool("shell-after", false, "Run shell after task scripts")
	abend          = flag.Bool("abend", false, "Stop without restoring on first error")
	restore        = flag.Bool("restore", false, "Run only the restore scripts")
	discard        = flag.Bool("discard", false, "Discard reused servers without running")
	artifacts      = flag.String("artifacts", "", "Where to store task artifacts")
	logs           = flag.String("logs", "", "Where to store generated logs")
	json           = flag.String("json", "", "Where to store json results output")
	seed           = flag.Int64("seed", 0, "Seed for job order permutation")
	repeat         = flag.Int("repeat", 0, "Number of times to repeat each task")
	garbageCollect = flag.Bool("gc", false, "Garbage collect backend resources when possible")
	perf           = flag.Bool("perf", false, "Show tasks output with datetime")
	live           = flag.Bool("live", false, "Show live tasks output")
	workers        = flag.Int("workers", 0, "Number of workers to use on each system")
	order          = flag.Bool("order", false, "Follow the tasks order passed as parameter")
)

const interruptShutdownTimeout = 5 * time.Second
const discardTimeout = 3 * time.Minute

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		var attachErr *attachedExitError
		if errors.As(err, &attachErr) {
			os.Exit(attachErr.status)
		}
		os.Exit(1)
	}
}

// attachedExitError preserves the exit status returned by an attached command.
type attachedExitError struct {
	status int
}

// Error describes a nonzero exit status from the remote command.
func (e *attachedExitError) Error() string {
	return fmt.Sprintf("remote command exited with status %d", e.status)
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "exec" {
		return runExec(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "continue" {
		return runContinue(os.Args[2:])
	}

	mrand.Seed(time.Now().UnixNano())
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	spread.Logger = log.New(os.Stdout, "", 0)
	spread.Verbose = *verbose
	spread.Debug = *vverbose

	var other bool
	for _, b := range []bool{*debug, *debugSocket, *shell, *shellBefore || *shellAfter, *abend, *restore} {
		if b && other {
			return fmt.Errorf("cannot have more than one of -debug, -debug-socket, -shell, -shell-before/after, -abend, and -restore")

		}
		other = other || b
	}
	password := *pass
	if password == "" {
		buf := make([]byte, 8)
		_, err := rand.Read(buf)
		if err != nil {
			return fmt.Errorf("cannot generate random password: %v", err)
		}
		password = fmt.Sprintf("%x", buf)
	}

	var filter spread.Filter
	var err error
	if args := flag.Args(); len(args) > 0 {
		filter, err = spread.NewFilter(args)
		if err != nil {
			return err
		}
	}

	options := &spread.Options{
		Password:       password,
		Filter:         filter,
		Reuse:          *reuse,
		ReusePid:       *reusePid,
		Resend:         *resend,
		Debug:          *debug,
		DebugSocket:    *debugSocket,
		NoDebug:        *noDebug,
		Shell:          *shell,
		ShellBefore:    *shellBefore,
		ShellAfter:     *shellAfter,
		Abend:          *abend,
		Restore:        *restore,
		Discard:        *discard,
		Artifacts:      *artifacts,
		Logs:           *logs,
		Json:           *json,
		Seed:           *seed,
		Repeat:         *repeat,
		GarbageCollect: *garbageCollect,
		Perf:           *perf,
		Live:           *live,
		Workers:        *workers,
		Order:          *order,
	}

	project, err := spread.Load(".")
	if err != nil {
		return err
	}

	if *list {
		jobs, err := project.Jobs(options)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			fmt.Println(job.Name)
		}
		return nil
	}

	if options.Discard && options.ReusePid == 0 {
		options.Reuse = true
	}

	runRunner := func() error {
		runner, err := spread.Start(project, options)
		if err != nil {
			return err
		}

		interrupts := make(chan os.Signal, 1)
		terminations := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		signal.Notify(terminations, syscall.SIGTERM)
		defer signal.Stop(interrupts)
		defer signal.Stop(terminations)
		go func() {
			sig := waitForInitialSignal(interrupts, terminations)
			if sig == syscall.SIGTERM {
				printf("Terminated, cleaning up (send another signal to exit immediately)...")
			} else {
				printf("Interrupted, cleaning up (press Ctrl+C again to exit immediately)...")
			}
			exitCode := stopOnSignal(sig, interrupts, terminations, runner.Stop, interruptShutdownTimeout)
			if exitCode != 0 {
				printf("Cleanup did not finish within %s or was interrupted again; exiting immediately.", interruptShutdownTimeout)
				os.Exit(exitCode)
			}
		}()

		return runner.Wait()
	}

	if options.Discard {
		return runDiscardWithTimeout(discardTimeout, runRunner)
	}
	return runRunner()
}

func runDiscardWithTimeout(timeout time.Duration, run func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- run()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("discard timed out after %s", timeout)
	}
}

func waitForInitialSignal(interrupts, terminations <-chan os.Signal) os.Signal {
	select {
	case sig := <-terminations:
		return sig
	case sig := <-interrupts:
		return sig
	}
}

func stopOnSignal(first os.Signal, interrupts, terminations <-chan os.Signal, stop func() error, timeout time.Duration) int {
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-stopped:
		return 0
	case sig := <-interrupts:
		return signalExitCode(sig)
	case sig := <-terminations:
		return signalExitCode(sig)
	case <-timer.C:
		return signalExitCode(first)
	}
}

func signalExitCode(sig os.Signal) int {
	if sig == syscall.SIGTERM {
		return 128 + int(syscall.SIGTERM)
	}
	return 130
}

// runExec sends a command to the socket created by a paused Spread shell.
func runExec(args []string) error {
	if len(args) < 3 || args[1] != "--" {
		return fmt.Errorf("usage: spread exec SOCKET -- COMMAND")
	}
	output, exitCode, err := spread.AttachCommand(args[0], strings.Join(args[2:], " "))
	if _, writeErr := os.Stdout.Write(output); writeErr != nil {
		return fmt.Errorf("cannot write remote command output: %v", writeErr)
	}
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return &attachedExitError{status: exitCode}
	}
	return nil
}

func runContinue(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: spread continue SOCKET")
	}
	return spread.StopDebugSocket(args[0])
}

func printf(format string, v ...interface{}) {
	if spread.Logger != nil {
		spread.Logger.Output(2, pretty.Sprintf(format, v...))
	}
}

func parseReuseEntry(entry string) (backend string, addrs []string) {
	if i := strings.Index(entry, ":"); i > 0 {
		return entry[:i], strings.Split(entry[i+1:], ",")
	}
	return "", nil
}
