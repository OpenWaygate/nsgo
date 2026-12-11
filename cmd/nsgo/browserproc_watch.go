//go:build darwin || linux || windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// The same private entry points work when re-executing either nsgo or its test
// binary, before main or TestMain can parse the arguments.
func init() {
	if len(os.Args) < 3 {
		return
	}
	var (
		cmd  *exec.Cmd
		kind watchdogKind
	)
	switch os.Args[1] {
	case browserWatchdogCommand:
		kind = watchdogBrowser
		cmd = exec.Command(os.Args[2], os.Args[3:]...)
		cmd.Stderr = os.Stderr
	case serviceWatchdogCommand:
		if len(os.Args) != 3 {
			return
		}
		kind = watchdogService
		cmd = serviceCommand(os.Args[2])
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	case testWatchdogCommand:
		kind = watchdogTest
		cmd = exec.Command(os.Args[2], os.Args[3:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	default:
		return
	}
	// The owner arms the lifetime guard before allowing the child to start.
	// If it dies during launch, the inherited read end gets EOF instead.
	var start [1]byte
	if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
		os.Exit(0)
	}
	killedByOwner, err := runWatchedChild(cmd, kind)
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() != -1 {
			os.Exit(exit.ExitCode())
		}
		if !killedByOwner {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
	os.Exit(0)
}

func startWatchedProcess(watch *exec.Cmd, beforeStart func(*exec.Cmd) error, afterStart func()) (watchedProcess, error) {
	input, control, err := os.Pipe()
	if err != nil {
		if afterStart != nil {
			afterStart()
		}
		return watchedProcess{}, err
	}
	watch.Stdin = input
	prepareBrowserWatchdog(watch)
	if beforeStart != nil {
		if err := beforeStart(watch); err != nil {
			input.Close()
			control.Close()
			if afterStart != nil {
				afterStart()
			}
			return watchedProcess{}, err
		}
	}
	err = watch.Start()
	input.Close()
	if afterStart != nil {
		afterStart()
	}
	if err != nil {
		control.Close()
		return watchedProcess{}, err
	}
	terminate, kill, err := ownBrowserWatchdog(watch, control)
	if err != nil {
		control.Close()
		watch.Wait()
		return watchedProcess{}, err
	}
	if _, err := control.Write([]byte{1}); err != nil {
		kill()
		watch.Wait()
		return watchedProcess{}, err
	}
	return watchedProcess{
		wait: func() error {
			defer kill()
			return watch.Wait()
		},
		terminate: terminate,
		kill:      kill,
	}, nil
}

func startBrowserProcess(path string, args []string, log *os.File, pipes browserPipes) (browserProcess, error) {
	closeChildPipes := func() {
		if pipes.in != nil {
			pipes.in.Close()
		}
		if pipes.out != nil {
			pipes.out.Close()
		}
	}
	self, err := os.Executable()
	if err != nil {
		closeChildPipes()
		return browserProcess{}, err
	}
	watch := exec.Command(self, append([]string{browserWatchdogCommand, path}, args...)...)
	watch.Stderr = log
	return startWatchedProcess(watch, func(w *exec.Cmd) error {
		return attachBrowserWatchdogPipes(w, pipes)
	}, closeChildPipes)
}

func startWatchedServiceProcess(run, dir string, stdout, stderr io.Writer) (watchedProcess, error) {
	self, err := os.Executable()
	if err != nil {
		return watchedProcess{}, err
	}
	watch := exec.Command(self, serviceWatchdogCommand, run)
	watch.Dir = dir
	watch.Stdout, watch.Stderr = stdout, stderr
	return startWatchedProcess(watch, nil, nil)
}

func startTestProcess(ctx context.Context, cmd *exec.Cmd, stderr io.Writer) (watchedProcess, io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return watchedProcess{}, nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return watchedProcess{}, nil, err
	}
	if cmd.Err != nil {
		return watchedProcess{}, nil, cmd.Err
	}
	args := append([]string{testWatchdogCommand, cmd.Path}, cmd.Args[1:]...)
	watch := exec.Command(self, args...)
	watch.Dir = cmd.Dir
	watch.Env = cmd.Env
	watch.Stderr = stderr
	stdout, err := watch.StdoutPipe()
	if err != nil {
		return watchedProcess{}, nil, err
	}
	proc, err := startWatchedProcess(watch, nil, nil)
	if err != nil {
		return watchedProcess{}, nil, err
	}
	stopCancel := context.AfterFunc(ctx, proc.kill)
	wait := proc.wait
	proc.wait = func() error {
		defer stopCancel()
		return wait()
	}
	return proc, stdout, nil
}
