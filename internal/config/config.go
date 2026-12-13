// Package config loads fsfeed's YAML config and tokens file.
package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultIgnoreDirs are NAS housekeeping directories (Synology, QNAP) that
// are never watched unless a root sets its own ignore_dirs.
var DefaultIgnoreDirs = []string{
	"@eaDir",
	"#recycle",
	"#snapshot",
	".SynologyWorkingDirectory",
	"@tmp",
	".@__thumb",
	"@Recycle",
}

const (
	DefaultListen     = "0.0.0.0:8095"
	DefaultMaxEntries = 100000
	minMaxEntries     = 1000
	minTokenLength    = 16
)

type Config struct {
	Listen     string `yaml:"listen"`
	TokensFile string `yaml:"tokens_file"`
	MaxEntries int    `yaml:"max_entries"`
	Roots      []Root `yaml:"roots"`
}

type Root struct {
	Name string `yaml:"name"`
	Path string `yaml:"path"`
	// IgnoreDirs replaces DefaultIgnoreDirs when set (even to an empty list).
	IgnoreDirs []string `yaml:"ignore_dirs"`
	// IgnoreFiles are base-name globs added to the (empty) default.
	IgnoreFiles []string `yaml:"ignore_files"`
	// ignoreDirsSet records whether ignore_dirs appeared in the file.
	ignoreDirsSet bool
}

// UnmarshalYAML tells an absent ignore_dirs apart from an empty one.
func (r *Root) UnmarshalYAML(n *yaml.Node) error {
	type plain Root
	if err := n.Decode((*plain)(r)); err != nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "ignore_dirs" {
			r.ignoreDirsSet = true
		}
	}
	return nil
}

var rootName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Load reads, defaults and validates the config at p.
func Load(p string) (*Config, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse defaults and validates a config document.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.MaxEntries == 0 {
		c.MaxEntries = DefaultMaxEntries
	}
	for i := range c.Roots {
		if !c.Roots[i].ignoreDirsSet {
			c.Roots[i].IgnoreDirs = append([]string(nil), DefaultIgnoreDirs...)
		}
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	var errs []error
	if c.TokensFile == "" {
		errs = append(errs, errors.New("tokens_file is required"))
	}
	if c.MaxEntries < minMaxEntries {
		errs = append(errs, fmt.Errorf("max_entries must be at least %d", minMaxEntries))
	}
	if len(c.Roots) == 0 {
		errs = append(errs, errors.New("at least one root is required"))
	}
	seen := map[string]bool{}
	for i, r := range c.Roots {
		label := fmt.Sprintf("roots[%d]", i)
		if r.Name != "" {
			label = fmt.Sprintf("root %q", r.Name)
		}
		if !rootName.MatchString(r.Name) {
			errs = append(errs, fmt.Errorf("%s: name must match %s", label, rootName))
		} else if seen[r.Name] {
			errs = append(errs, fmt.Errorf("%s: name used twice", label))
		}
		seen[r.Name] = true
		if !filepath.IsAbs(r.Path) {
			errs = append(errs, fmt.Errorf("%s: path must be absolute", label))
		}
		for _, d := range r.IgnoreDirs {
			if d == "" || strings.ContainsRune(d, '/') {
				errs = append(errs, fmt.Errorf("%s: ignore_dirs entry %q must be a single directory name", label, d))
			}
		}
		for _, g := range r.IgnoreFiles {
			if _, err := path.Match(g, "x"); err != nil || strings.ContainsRune(g, '/') {
				errs = append(errs, fmt.Errorf("%s: ignore_files glob %q is invalid", label, g))
			}
		}
	}
	for i, a := range c.Roots {
		for _, b := range c.Roots[i+1:] {
			pa, pb := filepath.Clean(a.Path), filepath.Clean(b.Path)
			if pa == pb || strings.HasPrefix(pb, pa+"/") || strings.HasPrefix(pa, pb+"/") {
				errs = append(errs, fmt.Errorf("roots %q and %q overlap; one directory can belong to only one root", a.Name, b.Name))
			}
		}
	}
	return errors.Join(errs...)
}

// Tokens maps a token to the name of whoever holds it.
type Tokens map[string]string

// LoadTokens reads a tokens file: one "name: token" per line, # comments and
// blank lines ignored. The file must not be readable by group or others.
func LoadTokens(p string) (Tokens, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by group or others (mode %o); chmod 600 it", p, fi.Mode().Perm())
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return ParseTokens(data)
}

// ParseTokens parses tokens file contents.
func ParseTokens(data []byte) (Tokens, error) {
	t := Tokens{}
	names := map[string]bool{}
	var errs []error
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, tok, ok := strings.Cut(line, ":")
		name, tok = strings.TrimSpace(name), strings.TrimSpace(tok)
		switch {
		case !ok || name == "" || tok == "":
			errs = append(errs, fmt.Errorf("tokens line %d: expected \"name: token\"", n))
		case len(tok) < minTokenLength:
			errs = append(errs, fmt.Errorf("tokens line %d (%s): token shorter than %d characters", n, name, minTokenLength))
		case names[name]:
			errs = append(errs, fmt.Errorf("tokens line %d: name %q used twice", n, name))
		case t[tok] != "":
			errs = append(errs, fmt.Errorf("tokens line %d (%s): same token as %s", n, name, t[tok]))
		default:
			t[tok] = name
			names[name] = true
		}
	}
	if err := sc.Err(); err != nil {
		errs = append(errs, err)
	}
	if len(t) == 0 && len(errs) == 0 {
		errs = append(errs, errors.New("tokens file has no tokens"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return t, nil
}
