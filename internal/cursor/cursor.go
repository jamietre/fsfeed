// Package cursor formats and parses the opaque cursors consumers hold:
// "<run id>.<sequence>".
package cursor

import (
	"crypto/rand"
	"encoding/base32"
	"errors"
	"strconv"
	"strings"
)

var enc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewRunID returns 8 random lowercase base32 characters, chosen once per
// process start.
func NewRunID() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand doesn't fail on Linux
	}
	return enc.EncodeToString(b)
}

// Format builds a cursor.
func Format(run string, seq uint64) string {
	return run + "." + strconv.FormatUint(seq, 10)
}

// ErrMalformed is returned for a cursor that isn't "<run>.<seq>".
var ErrMalformed = errors.New("malformed cursor")

// Parse splits a cursor into run id and sequence.
func Parse(s string) (run string, seq uint64, err error) {
	run, num, ok := strings.Cut(s, ".")
	if !ok || run == "" || len(run) > 64 || strings.ContainsAny(run, ". ") {
		return "", 0, ErrMalformed
	}
	seq, err = strconv.ParseUint(num, 10, 64)
	if err != nil {
		return "", 0, ErrMalformed
	}
	return run, seq, nil
}
