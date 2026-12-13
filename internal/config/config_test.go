package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(`
tokens_file: /etc/fsfeed/tokens
roots:
  - name: pictures
    path: /volume1/data/pictures
  - name: music
    path: /volume1/music
    ignore_dirs: []
    ignore_files: ["*.tmp"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != DefaultListen || c.MaxEntries != DefaultMaxEntries {
		t.Errorf("defaults not applied: %+v", c)
	}
	if !slices.Equal(c.Roots[0].IgnoreDirs, DefaultIgnoreDirs) {
		t.Errorf("absent ignore_dirs should give the default list, got %v", c.Roots[0].IgnoreDirs)
	}
	if len(c.Roots[1].IgnoreDirs) != 0 {
		t.Errorf("explicit empty ignore_dirs should stay empty, got %v", c.Roots[1].IgnoreDirs)
	}
	if !slices.Equal(c.Roots[1].IgnoreFiles, []string{"*.tmp"}) {
		t.Errorf("ignore_files: %v", c.Roots[1].IgnoreFiles)
	}
}

func TestValidationReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte(`
max_entries: 10
roots:
  - name: "bad name"
    path: relative/path
  - name: dup
    path: /a
  - name: dup
    path: /b
    ignore_dirs: ["a/b"]
    ignore_files: ["[unclosed"]
`))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"tokens_file is required",
		"max_entries must be at least",
		`root "bad name": name must match`,
		"path must be absolute",
		"name used twice",
		"single directory name",
		`glob "[unclosed" is invalid`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestOverlappingRootsRejected(t *testing.T) {
	_, err := Parse([]byte("tokens_file: /t\nroots:\n  - {name: a, path: /data/pictures}\n  - {name: b, path: /data/pictures/2024}\n  - {name: c, path: /data/pictures2}\n"))
	if err == nil || !strings.Contains(err.Error(), `"a" and "b" overlap`) || strings.Contains(err.Error(), `"c"`) {
		t.Fatalf("got %v", err)
	}
}

func TestUnknownFieldsRejected(t *testing.T) {
	_, err := Parse([]byte("tokens_file: /t\nlisten_addr: x\nroots: [{name: a, path: /a}]\n"))
	if err == nil || !strings.Contains(err.Error(), "listen_addr") {
		t.Fatalf("expected unknown-field error, got %v", err)
	}
}

func TestNoRoots(t *testing.T) {
	_, err := Parse([]byte("tokens_file: /t\n"))
	if err == nil || !strings.Contains(err.Error(), "at least one root") {
		t.Fatalf("got %v", err)
	}
}

func TestParseTokens(t *testing.T) {
	tok, err := ParseTokens([]byte(`
# consumers
phototag: aaaaaaaaaaaaaaaaaaaa
indexer : bbbbbbbbbbbbbbbbbbbb
`))
	if err != nil {
		t.Fatal(err)
	}
	if tok["aaaaaaaaaaaaaaaaaaaa"] != "phototag" || tok["bbbbbbbbbbbbbbbbbbbb"] != "indexer" {
		t.Errorf("got %v", tok)
	}

	_, err = ParseTokens([]byte(`
nocolon
short: abc
a: cccccccccccccccccccc
a: dddddddddddddddddddd
b: cccccccccccccccccccc
`))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"line 2", "shorter than", `name "a" used twice`, "same token as a"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}

	if _, err := ParseTokens([]byte("# nothing\n")); err == nil {
		t.Error("empty tokens file should be an error")
	}
}

func TestLoadTokensChecksPermissions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(p, []byte("a: aaaaaaaaaaaaaaaaaaaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokens(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("expected permission error, got %v", err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokens(p); err != nil {
		t.Fatal(err)
	}
}
