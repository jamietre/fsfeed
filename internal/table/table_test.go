package table

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 13, 21, 0, 0, 0, time.UTC)

func paths(cs []Change) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = fmt.Sprintf("%s:%s:%s", c.Path, c.Type, c.Op)
	}
	return out
}

func eq(t *testing.T, got []Change, want ...string) {
	t.Helper()
	g := paths(got)
	if fmt.Sprint(g) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", g, want)
	}
}

func TestCoalescingAndOrder(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	tb.Record("a.jpg", File, Changed, now)
	tb.Record("b.jpg", File, Changed, now)
	tb.Record("a.jpg", File, Changed, now) // moves to the end
	tb.Record("c.jpg", File, Removed, now)

	all, more := tb.Since(0, 100)
	if more {
		t.Fatal("unexpected more")
	}
	eq(t, all, "b.jpg:file:changed", "a.jpg:file:changed", "c.jpg:file:removed")
	if tb.Len() != 3 {
		t.Fatalf("len %d", tb.Len())
	}
	// After a's first change (seq 1) and b (seq 2): a again and c.
	got, _ := tb.Since(2, 100)
	eq(t, got, "a.jpg:file:changed", "c.jpg:file:removed")
	if got[0].Seq != 3 || got[1].Seq != 4 {
		t.Fatalf("seqs %d %d", got[0].Seq, got[1].Seq)
	}
}

func TestPaging(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	for i := range 5 {
		tb.Record(fmt.Sprintf("%d.jpg", i), File, Changed, now)
	}
	p1, more := tb.Since(0, 2)
	eq(t, p1, "0.jpg:file:changed", "1.jpg:file:changed")
	if !more {
		t.Fatal("expected more")
	}
	p2, more := tb.Since(p1[1].Seq, 2)
	eq(t, p2, "2.jpg:file:changed", "3.jpg:file:changed")
	if !more {
		t.Fatal("expected more")
	}
	p3, more := tb.Since(p2[1].Seq, 2)
	eq(t, p3, "4.jpg:file:changed")
	if more {
		t.Fatal("no more expected")
	}
	// Exactly limit left: more is false.
	p, more := tb.Since(3, 2)
	if len(p) != 2 || more {
		t.Fatalf("got %d more=%v", len(p), more)
	}
}

func TestEvictionRaisesFloor(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 3)
	for i := range 5 {
		tb.Record(fmt.Sprintf("%d.jpg", i), File, Changed, now)
	}
	if tb.Len() != 3 {
		t.Fatalf("len %d", tb.Len())
	}
	if tb.Floor() != 2 {
		t.Fatalf("floor %d", tb.Floor())
	}
	got, _ := tb.Since(tb.Floor(), 10)
	eq(t, got, "2.jpg:file:changed", "3.jpg:file:changed", "4.jpg:file:changed")
}

func TestEvictionSkipsSupersededSlots(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 2)
	tb.Record("a", File, Changed, now) // 1, superseded
	tb.Record("b", File, Changed, now) // 2
	tb.Record("a", File, Changed, now) // 3
	tb.Record("c", File, Changed, now) // 4: evicts b (oldest live), not a
	got, _ := tb.Since(0, 10)
	eq(t, got, "a:file:changed", "c:file:changed")
	if tb.Floor() != 2 {
		t.Fatalf("floor %d", tb.Floor())
	}
}

func TestDirRemovedDropsDescendantsOnly(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	tb.Record("a/b/x.jpg", File, Changed, now)
	tb.Record("a/b/c/y.jpg", File, Changed, now)
	tb.Record("a/bc/z.jpg", File, Changed, now)
	tb.Record("a/b", Dir, Removed, now)
	got, _ := tb.Since(0, 10)
	eq(t, got, "a/bc/z.jpg:file:changed", "a/b:dir:removed")
}

func TestRaiseFloorNeverLowers(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	tb.RaiseFloor(10)
	tb.RaiseFloor(5)
	if tb.Floor() != 10 {
		t.Fatal(tb.Floor())
	}
}

func TestSharedSequenceAcrossTables(t *testing.T) {
	var seq atomic.Uint64
	a, b := New(&seq, 1000), New(&seq, 1000)
	a.Record("x", File, Changed, now)
	b.Record("y", File, Changed, now)
	got, _ := b.Since(0, 10)
	if got[0].Seq != 2 {
		t.Fatalf("seq %d", got[0].Seq)
	}
}

func TestCompactionKeepsAnswers(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	for i := range 5000 {
		tb.Record(fmt.Sprintf("%d", i%10), File, Changed, now)
	}
	if len(tb.order) > 2048 {
		t.Fatalf("order not compacted: %d", len(tb.order))
	}
	got, _ := tb.Since(0, 100)
	if len(got) != 10 || got[9].Seq != 5000 {
		t.Fatalf("got %d, last %d", len(got), got[len(got)-1].Seq)
	}
}

func TestConcurrentUse(t *testing.T) {
	var seq atomic.Uint64
	tb := New(&seq, 1000)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				tb.Record(fmt.Sprintf("%d/%d", w, i%50), File, Changed, now)
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				got, _ := tb.Since(0, 5000)
				seen := map[string]bool{}
				for i, c := range got {
					if i > 0 && c.Seq <= got[i-1].Seq {
						t.Error("not in sequence order")
						return
					}
					if seen[c.Path] {
						t.Error("path listed twice")
						return
					}
					seen[c.Path] = true
				}
			}
		}()
	}
	wg.Wait()
	got, _ := tb.Since(0, 5000)
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Fatal("not in sequence order")
		}
	}
	if len(got) != 200 {
		t.Fatalf("got %d", len(got))
	}
}
