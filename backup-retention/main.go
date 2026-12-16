// backup-retention prunes replicas on the receiver; senders cannot delete
// anything through the SSH filter. Without --apply it only previews.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/rany-me/btrfs-backup/internal/backup"
	"github.com/rany-me/btrfs-backup/internal/process"
	"golang.org/x/sys/unix"
)

type replica struct {
	path         string
	snapshotTime time.Time
	receivedAt   time.Time
	subvolumeID  uint64
	uuid         [16]byte
}

func readReplicas(directory string) ([]replica, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}

	var replicas []replica
	for _, entry := range entries {
		created, valid := backup.SnapshotTime(entry.Name(), filepath.Base(directory))
		if !valid || !entry.IsDir() {
			continue
		}

		path := filepath.Join(directory, entry.Name())
		if valid, err = backup.IsSubvolume(path); err != nil {
			return nil, err
		}
		if !valid {
			continue
		}

		info, readonly, err := backup.ReadSubvolumeState(path)
		if err != nil {
			return nil, err
		}
		if backup.Complete(info, readonly) {
			replicas = append(replicas, replica{path, created, info.ReceivedAt, info.ID, info.UUID})
		}
	}

	return replicas, nil
}

func civilDay(t time.Time) int64 {
	y, m, d := t.In(time.Local).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

// retained returns the paths to keep: the newest receive, anything received
// within the minimum or dated in the future, and the first replica of each
// daily, weekly and monthly bucket the policy still covers.
func retained(replicas []replica, now time.Time, policy backup.Policy) map[string]bool {
	keep := map[string]bool{}
	if len(replicas) == 0 {
		return keep
	}

	ordered := append([]replica(nil), replicas...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].receivedAt.Equal(ordered[j].receivedAt) {
			return ordered[i].subvolumeID < ordered[j].subvolumeID
		}

		return ordered[i].receivedAt.Before(ordered[j].receivedAt)
	})
	keep[ordered[len(ordered)-1].path] = true
	buckets := [3]map[int64]bool{{}, {}, {}}
	today := civilDay(now)
	for _, replica := range ordered {
		date := replica.snapshotTime.In(time.Local)
		day := civilDay(date)
		week := day - int64(date.Weekday())
		weekDate := time.Unix(week*86400, 0).UTC()
		// btrbk monthly buckets start on the first Sunday.
		month := int64(weekDate.Year()*12 + int(weekDate.Month()))
		if today-civilDay(replica.receivedAt) <= int64(policy.MinimumDays) || replica.snapshotTime.After(now) {
			keep[replica.path] = true
		}

		ages := []int64{today - day, (today - week) / 7, int64(now.Year()*12+int(now.Month())) - month}
		values := []int64{day, week, month}
		limits := []int{policy.Days, policy.Weeks, policy.Months}
		for tier, age := range ages {
			if age >= 0 && age <= int64(limits[tier]) && !buckets[tier][values[tier]] {
				buckets[tier][values[tier]] = true
				keep[replica.path] = true
			}
		}
	}

	return keep
}

func prune(directory string, now time.Time, policy backup.Policy, apply bool) error {
	replicas, err := readReplicas(directory)
	if err != nil {
		return err
	}

	keep := retained(replicas, now, policy)
	for _, replica := range replicas {
		if keep[replica.path] {
			continue
		}

		current, readonly, err := backup.ReadSubvolumeState(replica.path)
		if err != nil {
			return err
		}
		if current.UUID != replica.uuid || current.ID != replica.subvolumeID || !current.ReceivedAt.Equal(replica.receivedAt) || !readonly {
			return fmt.Errorf("backup changed during retention: %s", replica.path)
		}

		if !apply {
			if _, err := fmt.Printf("Would delete %s\n", replica.path); err != nil {
				return err
			}
			continue
		}

		if _, err := fmt.Printf("Deleting %s\n", replica.path); err != nil {
			return err
		}
		if err := backup.DeleteSubvolume(replica.path); err != nil {
			return err
		}
	}

	return nil
}

func run(config backup.Retention, apply bool) error {
	if err := backup.RequireMount(config.Root); err != nil {
		return err
	}

	now := time.Now()
	for _, directory := range config.Directories {
		if !backup.Within(directory, config.Root) {
			return fmt.Errorf("invalid backup directory: %s", directory)
		}

		if err := backup.CanonicalDirectory(directory); err != nil {
			return err
		}

		// A receive or a mirror run holds the shared lock; leave its directory for the next run.
		lock, err := backup.Lock(config.DirectoryLocks[directory], true)
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			if _, err := fmt.Printf("Skipping busy replica directory: %s\n", directory); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}

		err = prune(directory, now, config.Retention, apply)
		lock.Close()
		if err != nil {
			return err
		}
	}

	return nil
}

func main() {
	path := flag.String("config", "", "retention configuration")
	apply := flag.Bool("apply", false, "delete expired replicas")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 {
		process.Usage("backup-retention --config PATH [--apply]")
	}

	config, err := backup.LoadRetention(*path)
	if err == nil {
		err = run(config, *apply)
	}
	process.Exit(err, 1)
}
