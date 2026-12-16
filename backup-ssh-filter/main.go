// backup-ssh-filter is the forced command of a sender's SSH key. It accepts
// only the commands btrbk sends, and hands them to the privileged helpers.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/shlex"
	"github.com/rany-me/btrfs-backup/internal/backup"
	"github.com/rany-me/btrfs-backup/internal/process"
	"golang.org/x/sys/unix"
)

func commandWords(command string) ([]string, error) {
	// shlex treats # as a comment; SSH commands use literal # and optional pipes.
	var prepared strings.Builder
	var quote rune
	escaped := false
	for _, r := range command {
		if escaped {
			prepared.WriteRune(r)
			escaped = false
			continue
		}

		if r == '\\' && quote != '\'' {
			prepared.WriteRune(r)
			escaped = true
			continue
		}

		if quote != 0 {
			if r == quote {
				quote = 0
			}

			prepared.WriteRune(r)
			continue
		}

		if r == '\'' || r == '"' {
			quote = r
		}

		if r == '#' {
			prepared.WriteRune('\\')
		}

		if r == '|' {
			prepared.WriteString(" | ")
		} else {
			prepared.WriteRune(r)
		}
	}

	return shlex.Split(prepared.String())
}

func checkedTarget(value string, targets []string) (string, error) {
	target := strings.TrimRight(value, "/")
	if !slices.Contains(targets, target) {
		return "", errors.New("write destination is not an assigned replica directory")
	}

	return target, backup.CanonicalDirectory(target)
}

// parse returns the replica directory of a receive, or the words of a
// metadata query, or neither for a command that needs no action.
func parse(command string, targets []string) (target string, query []string, err error) {
	words, err := commandWords(command)
	if err != nil {
		return "", nil, err
	}
	if len(words) == 0 {
		return "", nil, errors.New("empty command")
	}

	program, piped := words, false
	if pipe := slices.Index(words, "|"); pipe >= 0 {
		program, piped = words[pipe+1:], true
		if !slices.Equal(words[:pipe], []string{"mbuffer", "-v", "1", "-q", "-m", "256m"}) || len(program) == 0 || slices.Contains(program, "|") {
			return "", nil, errors.New("only the configured receive buffer pipeline is permitted")
		}
	}

	privileged := len(program) >= 2 && slices.Equal(program[:2], []string{"sudo", "-n"})
	if privileged {
		program = program[2:]
	}
	if len(program) == 0 {
		return "", nil, errors.New("empty privileged command")
	}

	receiving := len(program) >= 2 && slices.Equal(program[:2], []string{"btrfs", "receive"})
	if piped && !receiving {
		return "", nil, errors.New("only the configured receive buffer pipeline is permitted")
	}
	if program[0] == "mkdir" {
		if len(program) != 3 || program[1] != "-p" {
			return "", nil, errors.New("only an existing replica directory may be requested")
		}
		_, err = checkedTarget(program[2], targets)
		return "", nil, err
	}
	if receiving {
		if !privileged || len(program) != 3 {
			return "", nil, errors.New("receive options are controlled by the receiver")
		}
		target, err = checkedTarget(program[2], targets)
		return target, nil, err
	}

	return "", words, nil
}

func receive(bufferCommand, receiveCommand []string) (code int, err error) {
	buffer := exec.Command(bufferCommand[0], bufferCommand[1:]...)
	buffer.Stdin = os.Stdin
	buffer.Stderr = os.Stderr
	buffer.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stream, err := buffer.StdoutPipe()
	if err != nil {
		return 1, err
	}

	if err = buffer.Start(); err != nil {
		return 1, err
	}

	receiver := exec.Command(receiveCommand[0], receiveCommand[1:]...)
	receiver.Stdin = stream
	receiver.Stdout = os.Stdout
	receiver.Stderr = os.Stderr
	defer func() {
		stream.Close()
		_ = unix.Kill(-buffer.Process.Pid, unix.SIGKILL)
		bufferErr := buffer.Wait()
		if code != 0 || err != nil {
			return
		}
		var exit *exec.ExitError
		if errors.As(bufferErr, &exit) {
			status := exit.Sys().(syscall.WaitStatus)
			// A completed receive may leave the buffer waiting for SSH input.
			if status.Signaled() && status.Signal() == unix.SIGKILL {
				return
			}
		}
		code, err = backup.CommandStatus(bufferErr)
	}()

	if err = receiver.Start(); err != nil {
		return 1, err
	}

	stream.Close()
	signals, stop := backup.Hangups()
	defer stop()

	done := make(chan error, 1)
	go func() { done <- receiver.Wait() }()
	select {
	case err = <-done:
		return backup.CommandStatus(err)
	case signum := <-signals:
		_ = unix.Kill(-buffer.Process.Pid, unix.SIGKILL)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}

		return 128 + int(signum.(syscall.Signal)), nil
	}
}

type helpers struct{ info, receive, buffer, limiter, window, sudo string }

func run(config backup.Receiver, h helpers) (int, error) {
	target, query, err := parse(os.Getenv("SSH_ORIGINAL_COMMAND"), config.Directories)
	switch {
	case err != nil:
		return 0, err

	case target != "":
		lock, err := backup.Lock(config.CommandLock, true)
		if err != nil {
			return 0, err
		}
		defer lock.Close()

		self, err := os.Executable()
		if err != nil {
			return 0, err
		}

		bufferCommand := []string{
			h.limiter,
			fmt.Sprintf("--as=%d:%d", config.Limits.MemoryBytes, config.Limits.MemoryBytes),
			"--", h.buffer,
			"-v", "1",
			"-q",
			"-m", "256m",
		}
		if h.window != "" {
			// The Go window supervisor must start before applying mbuffer's address-space limit.
			bufferCommand = append([]string{filepath.Join(filepath.Dir(self), "backup-window"), "run", h.window, h.limiter, "--"}, bufferCommand[1:]...)
		}

		return receive(bufferCommand, []string{h.sudo, "-n", h.receive, target})

	case query == nil:
		return 0, nil

	case slices.Equal(query, []string{"cat", "/proc/self/mountinfo"}):
		file, err := os.Open(query[1])
		if err != nil {
			return 0, err
		}
		defer file.Close()

		_, err = io.Copy(os.Stdout, file)
		return 0, err

	default:
		args := append([]string{"sudo", "-n", h.info}, query...)
		return 0, syscall.Exec(h.sudo, args, os.Environ())
	}
}

func main() {
	var h helpers
	path := flag.String("config", "", "receiver configuration")
	flag.StringVar(&h.info, "info", "", "metadata helper")
	flag.StringVar(&h.receive, "receive", "", "receive helper")
	flag.StringVar(&h.buffer, "buffer", "", "buffer executable")
	flag.StringVar(&h.limiter, "limiter", "", "prlimit executable")
	flag.StringVar(&h.window, "window", "", "buffer transfer window command")
	flag.StringVar(&h.sudo, "sudo", "", "sudo executable")
	flag.Parse()
	if *path == "" || h.info == "" || h.receive == "" || h.buffer == "" || h.limiter == "" || h.sudo == "" || flag.NArg() != 0 {
		process.Usage("backup-ssh-filter --config PATH --info COMMAND --receive COMMAND --buffer COMMAND --limiter PRLIMIT --sudo COMMAND [--window COMMAND]")
	}

	// Every failure of the filter itself is 255, as from ssh.
	config, err := backup.LoadReceiver(*path)
	if err != nil {
		process.Exit(err, 255)
	}
	code, err := run(config, h)
	if err != nil {
		process.Exit(err, 255)
	}
	os.Exit(code)
}
