// Package backup holds what the receiver-side backup tools share.
package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/rany-me/btrfs-backup/internal/process"
)

type Limits struct {
	MemoryBytes   uint64  `json:"memory_bytes"`
	Tasks         int     `json:"tasks"`
	WallSeconds   float64 `json:"wall_seconds"`
	ActiveSeconds float64 `json:"active_seconds"`
	IdleSeconds   float64 `json:"idle_seconds"`
}

// Receiver is the per-sender configuration of the SSH filter, the metadata
// helper and the confined receive.
type Receiver struct {
	Root           string            `json:"root"`
	Directories    []string          `json:"directories"`
	Staging        string            `json:"staging"`
	CommandLock    string            `json:"command_lock"`
	ReceiveLock    string            `json:"receive_lock"`
	DirectoryLocks map[string]string `json:"directory_locks"`
	Limits         Limits            `json:"limits"`
	TransferWindow string            `json:"transfer_window"`
	Btrfs          string            `json:"btrfs"`
	SystemdRun     string            `json:"systemd_run"`
}

type Policy struct {
	MinimumDays int `json:"minimum_days"`
	Days        int `json:"days"`
	Weeks       int `json:"weeks"`
	Months      int `json:"months"`
}

type Retention struct {
	Root           string            `json:"root"`
	Directories    []string          `json:"directories"`
	DirectoryLocks map[string]string `json:"directory_locks"`
	Retention      Policy            `json:"retention"`
}

func LoadReceiver(path string) (Receiver, error) {
	var config Receiver
	fields, err := load(path, &config,
		"root", "directories", "directory_locks", "staging", "command_lock", "receive_lock", "btrfs", "systemd_run",
		"limits.memory_bytes", "limits.tasks", "limits.wall_seconds", "limits.active_seconds", "limits.idle_seconds")
	if err != nil {
		return config, err
	}

	// Null means no window, but the key itself must be there: a configuration
	// that lost it would otherwise receive outside the billed window.
	if _, ok := fields["transfer_window"]; !ok {
		return config, errors.New("missing configuration field: transfer_window")
	}
	if l := config.Limits; l.MemoryBytes == 0 || l.Tasks <= 0 || l.WallSeconds <= 0 || l.ActiveSeconds <= 0 || l.IdleSeconds <= 0 {
		return config, errors.New("receive limits must be positive")
	}

	return config, nil
}

func LoadRetention(path string) (Retention, error) {
	var config Retention
	_, err := load(path, &config,
		"root", "directories", "directory_locks",
		"retention.minimum_days", "retention.days", "retention.weeks", "retention.months")
	if err != nil {
		return config, err
	}
	if p := config.Retention; p.MinimumDays < 0 || p.Days < 0 || p.Weeks < 0 || p.Months < 0 {
		return config, errors.New("retention periods must be nonnegative")
	}

	return config, nil
}

// load strictly decodes the file into config and requires every named field
// ("group.field" for a nested one) to be present and not null.
func load(path string, config any, required ...string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err = process.DecodeStrict(data, config); err != nil {
		return nil, err
	}

	var fields map[string]any
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}

	for _, name := range required {
		group, field, nested := strings.Cut(name, ".")
		value := fields[group]
		if nested {
			inner, _ := value.(map[string]any)
			value = inner[field]
		}
		if value == nil {
			return nil, fmt.Errorf("missing configuration field: %s", name)
		}
	}

	return fields, nil
}
