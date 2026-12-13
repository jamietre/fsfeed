// Package table holds one root's change table: the latest change per path,
// ordered by sequence number, capped in size.
package table

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Type string

const (
	File Type = "file"
	Dir  Type = "dir"
)

type Op string

const (
	Changed Op = "changed"
	Removed Op = "removed"
)

// Change is one path's latest recorded change.
type Change struct {
	Path string    `json:"path"`
	Type Type      `json:"type"`
	Op   Op        `json:"op"`
	Seq  uint64    `json:"seq"`
	At   time.Time `json:"at"`
}

type slot struct {
	seq  uint64
	path string
}

// Table is safe for concurrent use.
type Table struct {
	mu      sync.Mutex
	seq     *atomic.Uint64 // shared by all roots
	max     int
	entries map[string]Change
	// order holds every recorded (seq, path) in increasing seq order. A slot
	// is live only if entries[path].Seq == seq; superseded slots are skipped
	// and dropped on compaction.
	order []slot
	floor uint64
}

// New returns an empty table drawing sequence numbers from seq.
func New(seq *atomic.Uint64, maxEntries int) *Table {
	return &Table{seq: seq, max: maxEntries, entries: map[string]Change{}}
}

func (t *Table) live(s slot) bool {
	e, ok := t.entries[s.path]
	return ok && e.Seq == s.seq
}

// Record stores a change for path, replacing any earlier one. A removed
// directory also drops the entries under it: the consumer forgets the whole
// subtree anyway.
func (t *Table) Record(path string, typ Type, op Op, at time.Time) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if typ == Dir && op == Removed {
		prefix := path + "/"
		for p := range t.entries {
			if strings.HasPrefix(p, prefix) {
				delete(t.entries, p)
			}
		}
	}
	seq := t.seq.Add(1)
	t.entries[path] = Change{Path: path, Type: typ, Op: op, Seq: seq, At: at.UTC()}
	t.order = append(t.order, slot{seq, path})
	t.evict()
	t.compact()
	return seq
}

// evict drops the oldest entries beyond the cap and raises the floor.
func (t *Table) evict() {
	i := 0
	for len(t.entries) > t.max && i < len(t.order) {
		s := t.order[i]
		if t.live(s) {
			delete(t.entries, s.path)
			if s.seq > t.floor {
				t.floor = s.seq
			}
		}
		i++
	}
	if i > 0 {
		t.order = t.order[i:]
	}
}

// compact rebuilds order once superseded slots outnumber live ones.
func (t *Table) compact() {
	if len(t.order) < 1024 || len(t.order) < 2*len(t.entries) {
		return
	}
	kept := make([]slot, 0, len(t.entries))
	for _, s := range t.order {
		if t.live(s) {
			kept = append(kept, s)
		}
	}
	t.order = kept
}

// Since returns up to limit changes with sequence greater than after, in
// sequence order, and whether more remain.
func (t *Table) Since(after uint64, limit int) (changes []Change, more bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	i := sort.Search(len(t.order), func(i int) bool { return t.order[i].seq > after })
	for ; i < len(t.order); i++ {
		s := t.order[i]
		if !t.live(s) {
			continue
		}
		if len(changes) == limit {
			return changes, true
		}
		changes = append(changes, t.entries[s.path])
	}
	return changes, false
}

// RaiseFloor sets the floor to at least seq: cursors below it must resync.
// After lost events, pass a freshly taken sequence number, so every cursor
// issued before the loss is below it and cursors issued afterwards are not.
func (t *Table) RaiseFloor(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq > t.floor {
		t.floor = seq
	}
}

// Floor is the lowest cursor sequence the table can still answer for:
// cursors below it must resync. Eviction sets it to the highest evicted
// sequence (a consumer at exactly that sequence had already seen it).
func (t *Table) Floor() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.floor
}

// Len is the number of paths held.
func (t *Table) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}
