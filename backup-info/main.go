// backup-info answers btrbk's metadata queries about received replicas. It
// runs as root through sudo, so it re-validates everything it is handed.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/rany-me/btrfs-backup/internal/backup"
	"github.com/rany-me/btrfs-backup/internal/process"
)

// query validates a metadata command and returns it with a clean path and the
// configured btrfs executable.
func query(args []string, config backup.Receiver) ([]string, error) {
	if len(args) < 5 || !slices.Equal(args[:2], []string{"sudo", "-n"}) {
		return nil, errors.New("expected a privileged metadata query")
	}

	outside := errors.New("metadata path is outside the assigned backup directories")
	args = slices.Clone(args[2:])
	options, rawPath := args[:len(args)-1], args[len(args)-1]
	if slices.Contains(strings.Split(rawPath, string(os.PathSeparator)), "..") {
		return nil, outside
	}

	// An assigned directory, an ancestor of one up to the root, or a direct child of one.
	path := filepath.Clean(rawPath)
	if !slices.ContainsFunc(config.Directories, func(directory string) bool {
		return backup.Within(directory, path) || filepath.Dir(path) == directory
	}) || !backup.Within(path, config.Root) {
		return nil, outside
	}

	if err := backup.CanonicalDirectory(path); err != nil {
		return nil, err
	}

	valid := false
	switch {
	case len(args) >= 4 && slices.Equal(args[:3], []string{"btrfs", "subvolume", "list"}):
		valid = !slices.ContainsFunc(options[3:], func(option string) bool {
			return !slices.Contains([]string{"-a", "-c", "-u", "-q", "-R", "-r", "-o", "-d"}, option)
		})
	case len(args) >= 4 && slices.Equal(args[:3], []string{"btrfs", "subvolume", "show"}):
		valid = len(options) == 3 || slices.Equal(options[3:], []string{"--rootid=5"})
	case len(args) == 4 && slices.Equal(args[:3], []string{"btrfs", "filesystem", "usage"}):
		valid = true
	case slices.Equal(options, []string{"readlink", "-v", "-e"}), slices.Equal(options, []string{"test", "-d"}):
		valid = true
	}
	if !valid {
		return nil, errors.New("unsupported metadata command or options")
	}

	args[len(args)-1] = path
	if args[0] == "btrfs" {
		if !filepath.IsAbs(config.Btrfs) {
			return nil, errors.New("metadata executable must be an absolute path")
		}
		args[0] = config.Btrfs
	}

	return args, nil
}

func run(command []string, config backup.Receiver) error {
	args, err := query(command, config)
	if err != nil {
		return err
	}

	// query already requires an existing directory with no symlink components.
	switch args[0] {
	case "readlink":
		_, err = fmt.Println(args[len(args)-1])
		return err
	case "test":
		return nil
	default:
		return syscall.Exec(args[0], args, os.Environ())
	}
}

func main() {
	path := flag.String("config", "", "receiver configuration")
	flag.Parse()
	if *path == "" || flag.NArg() == 0 {
		process.Usage("backup-info --config PATH -- COMMAND [ARG...]")
	}

	config, err := backup.LoadReceiver(*path)
	if err == nil {
		err = run(flag.Args(), config)
	}
	process.Exit(err, 255)
}
