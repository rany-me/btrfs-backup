// Package process holds the few helpers every tool's main shares.
package process

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// DecodeStrict reads one JSON value into v, rejecting unknown fields and
// trailing data.
func DecodeStrict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

// Exit ends the process: quietly with status 0, or reporting err with code.
func Exit(err error, code int) {
	if err == nil {
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(code)
}

// Usage ends the process the way a rejected command line does.
func Usage(usage string) {
	fmt.Fprintln(os.Stderr, "usage:", usage)
	os.Exit(2)
}
