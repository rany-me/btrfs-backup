package backup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

const TransferWindowInterval = 5 * time.Second

// WindowOpen runs the window command: exit 0 is open, any other exit closed.
func WindowOpen(command string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := exec.CommandContext(ctx, command).Run()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return false, nil
	}

	return err == nil, err
}

// Hangups delivers the signals that end a transfer: sshd hanging up or
// systemd stopping the scope.
func Hangups() (signals chan os.Signal, stop func()) {
	signals = make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM)
	return signals, func() { signal.Stop(signals) }
}

// CommandStatus maps a finished command's error to its exit status; errors
// other than a child exit status are returned for reporting.
func CommandStatus(err error) (int, error) {
	if err == nil {
		return 0, nil
	}

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return WaitStatus(exit.Sys().(syscall.WaitStatus)), nil
	}

	return 1, err
}

func WaitStatus(status syscall.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}

	return status.ExitStatus()
}
