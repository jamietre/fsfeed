// Package watch turns inotify events under each root into change-table
// records, and tracks whether each root is fully watched.
package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/jamietre/fsfeed/internal/ignore"
	"github.com/jamietre/fsfeed/internal/table"
)

const dirMask = unix.IN_CLOSE_WRITE | unix.IN_MOVED_TO | unix.IN_MOVED_FROM |
	unix.IN_CREATE | unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

// Spec describes one root to watch.
type Spec struct {
	Name    string
	Path    string
	Ignore  *ignore.Matcher
	Table   *table.Table
	MaxSize int
}

// RootStatus is a root's state for /status and /healthz.
type RootStatus struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Dirs     int    `json:"dirs_watched"`
	Entries  int    `json:"entries"`
	Floor    uint64 `json:"floor"`
	Degraded bool   `json:"degraded"`
	Reason   string `json:"reason,omitempty"`
}

type root struct {
	Spec
	wds      map[int32]string // watch descriptor -> dir relative to root ("" = root)
	dirs     map[string]int32 // relative dir -> watch descriptor
	degraded bool
	reason   string
	retrying bool
}

// Watcher owns one inotify instance for all roots. Its methods are safe for
// concurrent use.
type Watcher struct {
	// Retry intervals for a missing root and for the watch limit. Set before
	// Start; tests shorten them.
	RetryMissing time.Duration
	RetryLimit   time.Duration

	log       *slog.Logger
	seq       *atomic.Uint64
	now       func() time.Time
	fd        int
	stopR     int
	stopW     int
	mu        sync.Mutex
	roots     []*root
	byName    map[string]*root
	byWD      map[int32]*root
	overflows atomic.Uint64
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
}

// New creates a watcher; Start begins watching.
func New(log *slog.Logger, seq *atomic.Uint64, specs []Spec) (*Watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("pipe2: %w", err)
	}
	w := &Watcher{
		RetryMissing: time.Minute,
		RetryLimit:   10 * time.Minute,
		log:          log,
		seq:          seq,
		now:          time.Now,
		fd:           fd,
		stopR:        p[0],
		stopW:        p[1],
		byName:       map[string]*root{},
		byWD:         map[int32]*root{},
		done:         make(chan struct{}),
	}
	for _, s := range specs {
		r := &root{Spec: s, wds: map[int32]string{}, dirs: map[string]int32{}}
		w.roots = append(w.roots, r)
		w.byName[s.Name] = r
	}
	return w, nil
}

// Start watches every root (a root that can't be fully watched is marked
// degraded and retried in the background) and starts reading events.
func (w *Watcher) Start(ctx context.Context) {
	w.ctx, w.cancel = context.WithCancel(ctx)
	w.mu.Lock()
	for _, r := range w.roots {
		if err := w.watchRoot(r); err != nil {
			w.degrade(r, err)
		} else {
			w.log.Info("watching root", "root", r.Name, "path", r.Path, "dirs", len(r.wds))
		}
	}
	w.mu.Unlock()
	go w.loop()
}

// Close stops the watcher and releases its file descriptors.
func (w *Watcher) Close() error {
	if w.cancel != nil {
		w.cancel()
		unix.Write(w.stopW, []byte{0})
		<-w.done
	}
	unix.Close(w.stopR)
	unix.Close(w.stopW)
	return unix.Close(w.fd)
}

// Table returns a root's change table, or nil for an unknown root.
func (w *Watcher) Table(name string) *table.Table {
	if r := w.byName[name]; r != nil {
		return r.Table
	}
	return nil
}

// Degraded reports whether a root can't currently be fully watched.
func (w *Watcher) Degraded(name string) (bool, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.byName[name]
	if r == nil {
		return false, ""
	}
	return r.degraded, r.reason
}

// Status reports every root's state.
func (w *Watcher) Status() []RootStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]RootStatus, 0, len(w.roots))
	for _, r := range w.roots {
		out = append(out, RootStatus{
			Name: r.Name, Path: r.Path, Dirs: len(r.wds),
			Entries: r.Table.Len(), Floor: r.Table.Floor(),
			Degraded: r.degraded, Reason: r.reason,
		})
	}
	return out
}

// Overflows counts inotify queue overflows since start.
func (w *Watcher) Overflows() uint64 { return w.overflows.Load() }

var errWatchLimit = errors.New("inotify watch limit reached (raise fs.inotify.max_user_watches)")

// watchRoot checks the root exists and watches its whole tree. Caller holds mu.
func (w *Watcher) watchRoot(r *root) error {
	fi, err := os.Stat(r.Path)
	if err != nil {
		return fmt.Errorf("root missing: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("root %s is not a directory", r.Path)
	}
	return w.addTree(r, "")
}

// addTree watches rel and every directory under it, skipping ignored ones.
// Directories that vanish mid-walk are skipped. Caller holds mu.
func (w *Watcher) addTree(r *root, rel string) error {
	start := filepath.Join(r.Path, filepath.FromSlash(rel))
	return filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == start && rel == "" {
				return err
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			w.log.Warn("can't read directory, skipping", "root", r.Name, "path", p, "err", err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		relp, _ := filepath.Rel(r.Path, p)
		relp = filepath.ToSlash(relp)
		if relp == "." {
			relp = ""
		}
		if relp != "" && r.Ignore.Dir(d.Name()) {
			return fs.SkipDir
		}
		wd, err := unix.InotifyAddWatch(w.fd, p, dirMask)
		switch {
		case errors.Is(err, unix.ENOSPC):
			return errWatchLimit
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
			return fs.SkipDir
		case err != nil:
			w.log.Warn("can't watch directory, skipping", "root", r.Name, "path", p, "err", err)
			return fs.SkipDir
		}
		w.track(r, int32(wd), relp)
		return nil
	})
}

func (w *Watcher) track(r *root, wd int32, rel string) {
	if old, ok := r.wds[wd]; ok && old != rel {
		delete(r.dirs, old)
	}
	if oldWD, ok := r.dirs[rel]; ok && oldWD != wd {
		delete(r.wds, oldWD)
		delete(w.byWD, oldWD)
	}
	r.wds[wd] = rel
	r.dirs[rel] = wd
	w.byWD[wd] = r
}

// removeTree stops watching rel and everything under it. Caller holds mu.
func (w *Watcher) removeTree(r *root, rel string) {
	prefix := rel + "/"
	for d, wd := range r.dirs {
		if d == rel || strings.HasPrefix(d, prefix) || rel == "" {
			unix.InotifyRmWatch(w.fd, uint32(wd))
			delete(r.dirs, d)
			delete(r.wds, wd)
			delete(w.byWD, wd)
		}
	}
}

// degrade marks a root as not fully watched and starts retrying. A missing
// root drops its watches; a watch-limit failure keeps what it has.
// Caller holds mu.
func (w *Watcher) degrade(r *root, err error) {
	if !r.degraded {
		w.log.Warn("root degraded", "root", r.Name, "path", r.Path, "reason", err.Error())
	}
	r.degraded = true
	r.reason = err.Error()
	if !errors.Is(err, errWatchLimit) {
		w.removeTree(r, "")
	}
	if r.retrying {
		return
	}
	r.retrying = true
	interval := w.RetryMissing
	if errors.Is(err, errWatchLimit) {
		interval = w.RetryLimit
	}
	go w.retry(r, interval)
}

func (w *Watcher) retry(r *root, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-t.C:
		}
		w.mu.Lock()
		if err := w.watchRoot(r); err != nil {
			r.reason = err.Error()
			w.mu.Unlock()
			continue
		}
		r.degraded, r.reason, r.retrying = false, "", false
		// Anyone who polled during the outage must rescan once more.
		r.Table.RaiseFloor(w.seq.Add(1))
		w.log.Info("root recovered", "root", r.Name, "dirs", len(r.wds))
		w.mu.Unlock()
		return
	}
}

func (w *Watcher) loop() {
	defer close(w.done)
	buf := make([]byte, 256*1024)
	fds := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}, {Fd: int32(w.stopR), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(fds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.log.Error("poll failed", "err", err)
			return
		}
		if fds[1].Revents != 0 {
			return
		}
		n, err := unix.Read(w.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				continue
			}
			w.log.Error("reading inotify", "err", err)
			return
		}
		w.mu.Lock()
		w.handleBuffer(buf[:n])
		w.mu.Unlock()
	}
}

func (w *Watcher) handleBuffer(b []byte) {
	for off := 0; off+unix.SizeofInotifyEvent <= len(b); {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&b[off]))
		nameBytes := b[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
		name := strings.TrimRight(string(nameBytes), "\x00")
		off += unix.SizeofInotifyEvent + int(ev.Len)
		w.handle(ev.Wd, ev.Mask, name)
	}
}

// handle applies one event. Caller holds mu.
func (w *Watcher) handle(wd int32, mask uint32, name string) {
	if mask&unix.IN_Q_OVERFLOW != 0 {
		w.overflow()
		return
	}
	r := w.byWD[wd]
	if r == nil {
		return // a watch we already dropped
	}
	dir, ok := r.wds[wd]
	if !ok {
		return
	}
	if mask&unix.IN_IGNORED != 0 {
		// The kernel removed this watch: the directory is gone or unmounted.
		if dir == "" {
			w.degrade(r, errors.New("root removed or unmounted"))
			return
		}
		delete(r.wds, wd)
		delete(r.dirs, dir)
		delete(w.byWD, wd)
		return
	}
	if dir == "" && mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0 {
		w.degrade(r, errors.New("root removed, moved or unmounted"))
		return
	}
	if name == "" {
		return // other self events; the parent reports the change
	}
	rel := path.Join(dir, name)
	now := w.now()
	if mask&unix.IN_ISDIR != 0 {
		if r.Ignore.Dir(name) {
			return
		}
		switch {
		case mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
			if err := w.addTree(r, rel); errors.Is(err, errWatchLimit) {
				w.degrade(r, err)
			}
			r.Table.Record(rel, table.Dir, table.Changed, now)
		case mask&(unix.IN_DELETE|unix.IN_MOVED_FROM) != 0:
			w.removeTree(r, rel)
			r.Table.Record(rel, table.Dir, table.Removed, now)
		}
		return
	}
	if r.Ignore.File(name) {
		return
	}
	switch {
	case mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO) != 0:
		r.Table.Record(rel, table.File, table.Changed, now)
	case mask&(unix.IN_DELETE|unix.IN_MOVED_FROM) != 0:
		r.Table.Record(rel, table.File, table.Removed, now)
	}
}

// overflow handles a lost-events signal: every cursor must resync, and
// directories created during the gap may be unwatched, so rewalk. Caller
// holds mu.
func (w *Watcher) overflow() {
	n := w.overflows.Add(1)
	floor := w.seq.Add(1)
	w.log.Warn("inotify queue overflowed; consumers will resync", "overflows", n)
	for _, r := range w.roots {
		r.Table.RaiseFloor(floor)
		if r.degraded {
			continue
		}
		if err := w.addTree(r, ""); err != nil {
			w.degrade(r, err)
		}
	}
}
