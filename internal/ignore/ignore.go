// Package ignore decides which directories and files a root skips.
package ignore

import "path"

// Matcher holds one root's ignore rules.
type Matcher struct {
	dirs  map[string]bool
	files []string
}

// New builds a Matcher. dirs are exact directory names; files are base-name
// globs (path.Match syntax), assumed valid (config validates them).
func New(dirs, files []string) *Matcher {
	m := &Matcher{dirs: make(map[string]bool, len(dirs)), files: files}
	for _, d := range dirs {
		m.dirs[d] = true
	}
	return m
}

// Dir reports whether a directory with this name is skipped, along with
// everything under it.
func (m *Matcher) Dir(name string) bool {
	return m.dirs[name]
}

// File reports whether a file with this base name is skipped.
func (m *Matcher) File(name string) bool {
	for _, g := range m.files {
		if ok, _ := path.Match(g, name); ok {
			return true
		}
	}
	return false
}
