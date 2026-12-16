package backup

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

type SubvolumeInfo struct {
	ID           uint64
	UUID         [16]byte
	ReceivedUUID [16]byte
	ReceivedAt   time.Time
}

var snapshotSuffix = regexp.MustCompile(`^\.(\d{8}(?:T\d{4}|T\d{6}[+-]\d{4})?)(?:_\d+)?$`)

// SnapshotTime parses the timestamp btrbk appends to a snapshot's basename, in
// any of its three formats.
func SnapshotTime(name, basename string) (time.Time, bool) {
	if !strings.HasPrefix(name, basename) {
		return time.Time{}, false
	}

	match := snapshotSuffix.FindStringSubmatch(strings.TrimPrefix(name, basename))
	if match == nil {
		return time.Time{}, false
	}

	if len(match[1]) == 20 {
		hours, _ := strconv.Atoi(match[1][16:18])
		minutes, _ := strconv.Atoi(match[1][18:20])
		if hours >= 24 || minutes >= 60 {
			return time.Time{}, false
		}
	}

	layout := map[int]string{
		8:  "20060102",
		13: "20060102T1504",
		20: "20060102T150405-0700",
	}[len(match[1])]
	parsed, err := time.ParseInLocation(layout, match[1], time.Local)
	if err != nil || parsed.Year() < 1970 {
		return time.Time{}, false
	}

	return parsed.In(time.Local), true
}

func Complete(info SubvolumeInfo, readonly bool) bool {
	return readonly && info.ReceivedUUID != [16]byte{} && info.ReceivedAt.After(time.Unix(0, 0))
}

// The two reads are not atomic; callers must retain their locking and identity checks.
func ReadSubvolumeState(path string) (SubvolumeInfo, bool, error) {
	info, err := SubvolumeInfoOf(path)
	if err != nil {
		return SubvolumeInfo{}, false, err
	}
	readonly, err := ReadOnly(path)
	return info, readonly, err
}
