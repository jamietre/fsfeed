package watch

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jamietre/fsfeed/internal/config"
	"github.com/jamietre/fsfeed/internal/ignore"
	"github.com/jamietre/fsfeed/internal/table"
)

type fixture struct {
	t    *testing.T
	dir  string
	seq  *atomic.Uint64
	tb   *table.Table
	w    *Watcher
	seen uint64
}

func setup(t *testing.T, prepare func(dir string)) *fixture {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "root")
	if prepare != nil {
		prepare(dir)
	} else if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var seq atomic.Uint64
	tb := table.New(&seq, 1000)
	w, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), &seq, []Spec{{
		Name:   "r",
		Path:   dir,
		Ignore: ignore.New(config.DefaultIgnoreDirs, []string{"*.tmp"}),
		Table:  tb,
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.RetryMissing = 50 * time.Millisecond
	w.RetryLimit = 50 * time.Millisecond
	w.Start(context.Background())
	t.Cleanup(func() { w.Close() })
	return &fixture{t: t, dir: dir, seq: &seq, tb: tb, w: w}
}

func (f *fixture) p(rel string) string { return filepath.Join(f.dir, filepath.FromSlash(rel)) }

func (f *fixture) write(rel string) {
	f.t.Helper()
	if err := os.WriteFile(f.p(rel), []byte("x"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) mkdir(rel string) {
	f.t.Helper()
	if err := os.MkdirAll(f.p(rel), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// expect waits until the changes since the last expect equal want (as
// "path:type:op"), in order.
func (f *fixture) expect(want ...string) {
	f.t.Helper()
	var got []string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cs, _ := f.tb.Since(f.seen, 1000)
		got = got[:0]
		for _, c := range cs {
			got = append(got, fmt.Sprintf("%s:%s:%s", c.Path, c.Type, c.Op))
		}
		if slices.Equal(got, want) {
			if len(cs) > 0 {
				f.seen = cs[len(cs)-1].Seq
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Fatalf("changes: got %v, want %v", got, want)
}

// quiet checks nothing new arrives for a short while.
func (f *fixture) quiet() {
	f.t.Helper()
	time.Sleep(200 * time.Millisecond)
	f.expect()
}

func TestFileWriteRenameDelete(t *testing.T) {
	f := setup(t, nil)
	f.write("a.jpg")
	f.expect("a.jpg:file:changed")

	if err := os.Rename(f.p("a.jpg"), f.p("b.jpg")); err != nil {
		t.Fatal(err)
	}
	f.expect("a.jpg:file:removed", "b.jpg:file:changed")

	if err := os.Remove(f.p("b.jpg")); err != nil {
		t.Fatal(err)
	}
	f.expect("b.jpg:file:removed")
}

func TestOpenWithoutWriteIsNotAChange(t *testing.T) {
	f := setup(t, func(dir string) {
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("x"), 0o644)
	})
	fh, err := os.Open(f.p("a.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(fh)
	fh.Close()
	if err := os.Chmod(f.p("a.jpg"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.quiet()
}

func TestExistingTreeIsWatched(t *testing.T) {
	f := setup(t, func(dir string) {
		os.MkdirAll(filepath.Join(dir, "2024", "06"), 0o755)
	})
	f.write("2024/06/x.jpg")
	f.expect("2024/06/x.jpg:file:changed")
	if s := f.w.Status()[0]; s.Dirs != 3 || s.Degraded {
		t.Fatalf("status %+v", s)
	}
}

func TestNewDirectoryIsWatchedAndReported(t *testing.T) {
	f := setup(t, nil)
	// Created and filled at once: the files may land before the watch exists,
	// which is why the directory itself is reported.
	f.mkdir("a/b")
	f.write("a/b/x.jpg")
	deadline := time.Now().Add(3 * time.Second)
	for {
		cs, _ := f.tb.Since(0, 100)
		if len(cs) > 0 && cs[0].Path == "a" && cs[0].Type == table.Dir && cs[0].Op == table.Changed {
			f.seen = cs[len(cs)-1].Seq
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no dir change for a: %v", cs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Later writes deep in the new tree are seen.
	time.Sleep(100 * time.Millisecond)
	cs, _ := f.tb.Since(0, 100)
	f.seen = cs[len(cs)-1].Seq
	f.write("a/b/y.jpg")
	f.expect("a/b/y.jpg:file:changed")
}

func TestDirectoryMovedInAndOut(t *testing.T) {
	f := setup(t, nil)
	outside := filepath.Join(filepath.Dir(f.dir), "outside")
	os.MkdirAll(filepath.Join(outside, "sub"), 0o755)
	os.WriteFile(filepath.Join(outside, "sub", "x.jpg"), []byte("x"), 0o644)

	if err := os.Rename(outside, f.p("in")); err != nil {
		t.Fatal(err)
	}
	f.expect("in:dir:changed")
	f.write("in/sub/y.jpg")
	f.expect("in/sub/y.jpg:file:changed")

	if err := os.Rename(f.p("in"), outside); err != nil {
		t.Fatal(err)
	}
	// The removal drops in/sub/y.jpg's entry too.
	f.expect("in:dir:removed")
	if f.w.Status()[0].Dirs != 1 {
		t.Fatalf("watches left behind: %+v", f.w.Status()[0])
	}
	// Writes in the moved-away tree aren't reported.
	os.WriteFile(filepath.Join(outside, "sub", "z.jpg"), []byte("x"), 0o644)
	f.quiet()
}

func TestRenameDirectoryWithinRoot(t *testing.T) {
	f := setup(t, func(dir string) { os.MkdirAll(filepath.Join(dir, "old", "sub"), 0o755) })
	if err := os.Rename(f.p("old"), f.p("new")); err != nil {
		t.Fatal(err)
	}
	f.expect("old:dir:removed", "new:dir:changed")
	f.write("new/sub/a.jpg")
	f.expect("new/sub/a.jpg:file:changed")
}

func TestDeleteDirectory(t *testing.T) {
	f := setup(t, func(dir string) {
		os.MkdirAll(filepath.Join(dir, "d"), 0o755)
		os.WriteFile(filepath.Join(dir, "d", "a.jpg"), []byte("x"), 0o644)
	})
	if err := os.RemoveAll(f.p("d")); err != nil {
		t.Fatal(err)
	}
	f.expect("d:dir:removed")
	if f.w.Status()[0].Dirs != 1 {
		t.Fatalf("status %+v", f.w.Status()[0])
	}
}

func TestIgnored(t *testing.T) {
	f := setup(t, func(dir string) { os.MkdirAll(filepath.Join(dir, "2024", "@eaDir", "x.jpg"), 0o755) })
	f.write("2024/@eaDir/x.jpg/SYNOPHOTO_THUMB_XL.jpg")
	f.mkdir("#recycle")
	f.write("#recycle/a.jpg")
	f.write("2024/a.jpg.tmp")
	f.quiet()
	if f.w.Status()[0].Dirs != 2 {
		t.Fatalf("ignored dirs watched: %+v", f.w.Status()[0])
	}
}

func TestMissingRootDegradesThenRecovers(t *testing.T) {
	f := setup(t, func(string) {}) // root not created
	if d, reason := f.w.Degraded("r"); !d || reason == "" {
		t.Fatalf("expected degraded, got %v %q", d, reason)
	}
	f.mkdir("")
	deadline := time.Now().Add(3 * time.Second)
	for {
		if d, _ := f.w.Degraded("r"); !d {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not recover")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.write("a.jpg")
	f.expect("a.jpg:file:changed")
}

func TestRootRemovedDegradesAndRaisesFloorOnRecovery(t *testing.T) {
	f := setup(t, nil)
	f.write("a.jpg")
	f.expect("a.jpg:file:changed")
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { d, _ := f.w.Degraded("r"); return d })
	f.mkdir("")
	waitFor(t, func() bool { d, _ := f.w.Degraded("r"); return !d })
	if f.tb.Floor() < f.seq.Load() {
		t.Fatalf("floor %d below head %d after recovery", f.tb.Floor(), f.seq.Load())
	}
}

func TestOverflowRaisesFloorAndRewalks(t *testing.T) {
	f := setup(t, nil)
	f.write("a.jpg")
	f.expect("a.jpg:file:changed")
	// A directory whose creation event was "lost": not watched yet.
	f.w.mu.Lock()
	os.Mkdir(f.p("lost"), 0o755)
	f.w.handle(-1, unix.IN_Q_OVERFLOW, "")
	f.w.mu.Unlock()
	if f.w.Overflows() != 1 || f.tb.Floor() < f.seen {
		t.Fatalf("overflows %d floor %d", f.w.Overflows(), f.tb.Floor())
	}
	waitFor(t, func() bool { return f.w.Status()[0].Dirs == 2 })
}

func TestUnknownRoot(t *testing.T) {
	f := setup(t, nil)
	if f.w.Table("nope") != nil {
		t.Fatal("unknown root should give nil")
	}
	if d, _ := f.w.Degraded("nope"); d {
		t.Fatal("unknown root isn't degraded")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
