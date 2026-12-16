//go:build !linux || !cgo

package backup

import "errors"

var errBtrfsUnavailable = errors.New("Btrfs operations require Linux and a build with libbtrfsutil")

func IsSubvolume(string) (bool, error) { return false, errBtrfsUnavailable }

func SubvolumeInfoOf(string) (SubvolumeInfo, error) {
	return SubvolumeInfo{}, errBtrfsUnavailable
}

func ReadOnly(string) (bool, error) { return false, errBtrfsUnavailable }

func DeleteSubvolume(string) error { return errBtrfsUnavailable }

func CreateSnapshot(string, string) error { return errBtrfsUnavailable }

func HasDescendants(string) (bool, error) { return false, errBtrfsUnavailable }
