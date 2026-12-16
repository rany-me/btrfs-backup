// backup-confined-receive runs as root for one sender. It re-executes itself
// in a resource-limited scope, receives the stream into a private staging
// directory, validates the result and only then publishes it.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/rany-me/btrfs-backup/internal/backup"
	"github.com/rany-me/btrfs-backup/internal/process"
	"golang.org/x/sys/unix"
)

func checkTarget(target string, config backup.Receiver) error {
	if !slices.Contains(config.Directories, target) || !filepath.IsAbs(target) || filepath.Clean(target) != target || !backup.Within(target, config.Root) {
		return errors.New("receive destination is not an assigned replica directory")
	}

	for path := target; ; path = filepath.Dir(path) {
		var info unix.Stat_t
		if err := unix.Lstat(path, &info); err != nil {
			return err
		}

		if info.Mode&unix.S_IFMT != unix.S_IFDIR || info.Uid != 0 || info.Mode&0022 != 0 {
			return errors.New("receive path must contain only root-owned, protected directories")
		}
		if path == filepath.Dir(path) {
			break
		}
	}

	return backup.RequireMount(config.Root)
}

// deadline tracks the three receive limits. Active and idle time only
// accumulate while the transfer window is open; wall time always does.
type deadline struct {
	limits            backup.Limits
	started, previous time.Time
	active, idle      time.Duration
}

func (d *deadline) update(opened, progress bool) error {
	now := time.Now()
	elapsed := now.Sub(d.previous)
	d.previous = now
	if opened {
		d.active += elapsed
		d.idle += elapsed
	}

	if progress {
		d.idle = 0
	}

	if now.Sub(d.started).Seconds() >= d.limits.WallSeconds {
		return errors.New("backup receive exceeded its wall-clock limit")
	}
	if d.active.Seconds() >= d.limits.ActiveSeconds {
		return errors.New("backup receive exceeded its active transfer limit")
	}
	if d.idle.Seconds() >= d.limits.IdleSeconds {
		return errors.New("backup receive made no progress before its idle limit")
	}

	return nil
}

type interrupted struct{ signal syscall.Signal }

func (e *interrupted) Error() string {
	return fmt.Sprintf("backup receive interrupted by %s", e.signal)
}

// supervise runs command with standard input relayed through a pipe, so that
// the stream stops while the transfer window is closed and the limits apply
// to its progress.
func supervise(command []string, config backup.Receiver) error {
	now := time.Now()
	limit := &deadline{limits: config.Limits, started: now, previous: now}
	inputFD := int(os.Stdin.Fd())
	flags, err := unix.FcntlInt(uintptr(inputFD), unix.F_GETFL, 0)
	if err != nil {
		return err
	}

	if err = unix.SetNonblock(inputFD, true); err != nil {
		return err
	}
	defer unix.FcntlInt(uintptr(inputFD), unix.F_SETFL, flags)

	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer writer.Close()

	child := exec.Command(command[0], command[1:]...)
	child.Stdin = reader
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = child.Start()
	reader.Close()
	if err != nil {
		return err
	}

	finished := false
	defer func() {
		if !finished {
			_ = unix.Kill(-child.Process.Pid, unix.SIGKILL)
			_ = child.Wait()
		}
	}()

	writeFD := int(writer.Fd())
	if err = unix.SetNonblock(writeFD, true); err != nil {
		return err
	}

	signals, stop := backup.Hangups()
	defer stop()

	var pending []byte
	buffer := make([]byte, 65536)
	opened := true
	var nextWindowCheck time.Time
	eof := false
	for {
		select {
		case sig := <-signals:
			return &interrupted{sig.(syscall.Signal)}
		default:
		}

		// Reap in this loop so cleanup retains the process-group ID while signaling.
		var status syscall.WaitStatus
		pid, waitErr := syscall.Wait4(child.Process.Pid, &status, syscall.WNOHANG, nil)
		if waitErr == syscall.EINTR {
			continue
		}

		if waitErr != nil {
			if waitErr == syscall.ECHILD {
				finished = true
				_ = child.Process.Release()
			}

			return waitErr
		}

		if pid != 0 {
			finished = true
			_ = child.Process.Release()
			if status.ExitStatus() == 0 {
				return nil
			}
			if status.Signaled() {
				return fmt.Errorf("backup receive failed: signal %s", status.Signal())
			}

			return fmt.Errorf("backup receive failed: exit status %d", status.ExitStatus())
		}

		if now := time.Now(); config.TransferWindow != "" && !now.Before(nextWindowCheck) {
			opened, err = backup.WindowOpen(config.TransferWindow)
			if err != nil {
				return err
			}

			nextWindowCheck = now.Add(backup.TransferWindowInterval)
		}

		if err = limit.update(opened, false); err != nil {
			return err
		}

		var poll []unix.PollFd
		if len(pending) > 0 {
			poll = []unix.PollFd{{Fd: int32(writeFD), Events: unix.POLLOUT}}
		} else if !eof {
			poll = []unix.PollFd{{Fd: int32(inputFD), Events: unix.POLLIN}}
		}

		_, err = unix.Poll(poll, 200)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if len(poll) == 0 || poll[0].Revents == 0 {
			continue
		}

		if len(pending) > 0 {
			written, err := unix.Write(writeFD, pending)
			if err == unix.EAGAIN || err == unix.EINTR {
				continue
			}
			if err != nil {
				return err
			}

			pending = pending[written:]
			if err = limit.update(opened, written > 0); err != nil {
				return err
			}
		} else {
			count, err := unix.Read(inputFD, buffer)
			if err == unix.EAGAIN || err == unix.EINTR {
				continue
			}
			if err != nil {
				return err
			}

			if count == 0 {
				eof = true
				writer.Close()
			} else {
				pending = buffer[:count]
			}
		}
	}
}

func publish(stage, target string) error {
	children, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	if len(children) != 1 {
		return errors.New("receive must produce exactly one replica")
	}

	child := children[0]
	if _, valid := backup.SnapshotTime(child.Name(), filepath.Base(target)); !valid {
		return errors.New("received replica has an invalid name")
	}

	replica := filepath.Join(stage, child.Name())
	valid := child.IsDir()
	if valid {
		if valid, err = backup.IsSubvolume(replica); err != nil {
			return err
		}
	}
	if !valid {
		return errors.New("received replica is not a subvolume")
	}

	info, readonly, err := backup.ReadSubvolumeState(replica)
	if err != nil {
		return err
	}
	if !backup.Complete(info, readonly) {
		return errors.New("received replica is not complete and read-only")
	}

	nested, err := backup.HasDescendants(replica)
	if err != nil {
		return err
	}
	if nested {
		return errors.New("received replica contains nested subvolumes")
	}

	// Read-only subvolumes cannot change parent; snapshots preserve received UUIDs.
	if err = backup.CreateSnapshot(replica, filepath.Join(target, child.Name())); err != nil {
		return err
	}

	return backup.DeleteSubvolume(replica)
}

func receive(target string, config backup.Receiver) error {
	staging := config.Staging
	if filepath.Dir(staging) != config.Root || filepath.Clean(staging) != staging {
		return errors.New("staging directory must be directly beneath the backup mount")
	}

	var stagingInfo, targetInfo unix.Stat_t
	if err := unix.Lstat(staging, &stagingInfo); err != nil {
		return err
	}
	if stagingInfo.Mode&unix.S_IFMT != unix.S_IFDIR || stagingInfo.Uid != 0 || stagingInfo.Mode&0077 != 0 {
		return errors.New("staging directory must be private and root-owned")
	}

	if err := unix.Stat(target, &targetInfo); err != nil {
		return err
	}
	if stagingInfo.Dev != targetInfo.Dev {
		return errors.New("staging and replica directories must share a filesystem")
	}

	// The sender controls what lands in the chroot, so it stays out of the
	// replica directory until validated. A failed stream is kept.
	stage, err := os.MkdirTemp(staging, "receive-")
	if err != nil {
		return err
	}

	err = supervise([]string{config.Btrfs, "receive", "--chroot", stage}, config)
	if err == nil {
		err = publish(stage, target)
	}
	if err == nil {
		err = os.Remove(stage)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Receive staging retained for inspection: %s\n", stage)
	}

	return err
}

func run(configPath, target string, config backup.Receiver, confined bool) error {
	if err := checkTarget(target, config); err != nil {
		return err
	}

	if confined {
		sender, err := backup.Lock(config.ReceiveLock, true)
		if err != nil {
			return err
		}
		defer sender.Close()

		directory, err := backup.Lock(config.DirectoryLocks[target], false)
		if err != nil {
			return err
		}
		defer directory.Close()

		return receive(target, config)
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}

	return syscall.Exec(config.SystemdRun, []string{
		config.SystemdRun,
		"--scope",
		"--quiet",
		"--collect",
		"--no-ask-password",
		"--expand-environment=no",
		"--property=DevicePolicy=closed",
		fmt.Sprintf("--property=MemoryMax=%d", config.Limits.MemoryBytes),
		"--property=MemorySwapMax=0",
		"--property=OOMPolicy=kill",
		fmt.Sprintf("--property=TasksMax=%d", config.Limits.Tasks),
		// Systemd durations accept decimal seconds, not scientific notation.
		"--property=RuntimeMaxSec=" + strconv.FormatFloat(config.Limits.WallSeconds, 'f', -1, 64),
		"--", self,
		"--config", configPath,
		"--confined",
		"--", target,
	}, os.Environ())
}

func main() {
	path := flag.String("config", "", "receiver configuration")
	confined := flag.Bool("confined", false, "run inside the receive scope")
	flag.Parse()
	if *path == "" || flag.NArg() != 1 {
		process.Usage("backup-confined-receive --config PATH [--confined] TARGET")
	}

	config, err := backup.LoadReceiver(*path)
	if err == nil {
		err = run(*path, flag.Arg(0), config, *confined)
	}

	var signaled *interrupted
	if errors.As(err, &signaled) {
		process.Exit(err, 128+int(signaled.signal))
	}
	process.Exit(err, 1)
}
