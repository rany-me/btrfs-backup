//go:build linux

// backup-window runs a stream buffer that is stopped whenever the transfer
// window closes and continued when it opens again. Traffic outside the window
// is billed per GB, so a transfer has to pause mid-stream.
package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/rany-me/btrfs-backup/internal/backup"
	"github.com/rany-me/btrfs-backup/internal/process"
	"golang.org/x/sys/unix"
)

// child is the re-executed half: it stops itself before becoming the command,
// so that not a byte moves until the parent has checked the window.
func child(parent int, command []string) error {
	if os.Getppid() != parent {
		return errors.New("backup buffer parent exited")
	}

	if err := unix.Kill(os.Getpid(), unix.SIGSTOP); err != nil {
		return err
	}

	return syscall.Exec(command[0], command, os.Environ())
}

func supervise(window string, command []string) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 1, err
	}

	args := append([]string{"child", strconv.Itoa(os.Getpid())}, command...)
	buffer := exec.Command(self, args...)
	buffer.Stdin = os.Stdin
	buffer.Stdout = os.Stdout
	buffer.Stderr = os.Stderr
	buffer.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	// Linux associates Pdeathsig with the creating thread, so keep that thread alive.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err = buffer.Start(); err != nil {
		return 1, err
	}

	pid := buffer.Process.Pid
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		_ = buffer.Process.Kill()
		_ = buffer.Wait()
		return 1, err
	}
	defer unix.Close(pidfd)

	waited := false
	var done chan error
	defer func() {
		_ = unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
		if !waited {
			if done == nil {
				_ = buffer.Wait()
			} else {
				<-done
			}
		}
	}()

	var status syscall.WaitStatus
	for {
		_, err = syscall.Wait4(pid, &status, syscall.WUNTRACED, nil)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return 1, err
	}

	if !status.Stopped() {
		waited = true
		_ = buffer.Process.Release()
		return backup.WaitStatus(status), nil
	}

	signals, stop := backup.Hangups()
	defer stop()

	done = make(chan error, 1)
	go func() { done <- buffer.Wait() }()
	ticker := time.NewTicker(backup.TransferWindowInterval)
	defer ticker.Stop()

	// The child starts stopped; check immediately before allowing it to exec.
	for {
		opened, err := backup.WindowOpen(window)
		if err != nil {
			return 1, err
		}
		requested := unix.SIGSTOP
		if opened {
			requested = unix.SIGCONT
		}
		if err = unix.PidfdSendSignal(pidfd, requested, nil, 0); err != nil && err != unix.ESRCH {
			return 1, err
		}

		select {
		case err = <-done:
			waited = true
			return backup.CommandStatus(err)
		case signum := <-signals:
			return 128 + int(signum.(syscall.Signal)), nil
		case <-ticker.C:
		}
	}
}

func main() {
	args := os.Args[1:]
	code, err := 1, error(nil)
	switch {
	case len(args) >= 3 && args[0] == "child":
		var parent int
		if parent, err = strconv.Atoi(args[1]); err == nil {
			err = child(parent, args[2:])
		}
	case len(args) >= 4 && args[0] == "run" && args[3] == "--":
		code, err = supervise(args[1], append([]string{args[2]}, args[4:]...))
	default:
		process.Usage("backup-window run WINDOW COMMAND -- [ARGS...]")
	}

	if err != nil {
		process.Exit(err, 1)
	}
	os.Exit(code)
}
