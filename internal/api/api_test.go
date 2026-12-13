package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jamietre/fsfeed/internal/config"
	"github.com/jamietre/fsfeed/internal/cursor"
	"github.com/jamietre/fsfeed/internal/table"
	"github.com/jamietre/fsfeed/internal/watch"
)

const token = "consumer-token-0123456789"

type fakeSource struct {
	tables   map[string]*table.Table
	degraded map[string]string
}

func (f *fakeSource) Table(n string) *table.Table { return f.tables[n] }
func (f *fakeSource) Degraded(n string) (bool, string) {
	r, ok := f.degraded[n]
	return ok, r
}
func (f *fakeSource) Overflows() uint64 { return 0 }
func (f *fakeSource) Status() []watch.RootStatus {
	var out []watch.RootStatus
	for n := range f.tables {
		r, d := f.degraded[n]
		out = append(out, watch.RootStatus{Name: n, Degraded: d, Reason: r})
	}
	return out
}

type harness struct {
	t   *testing.T
	srv *Server
	src *fakeSource
	tb  *table.Table
	ts  *httptest.Server
	log *bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	var seq atomic.Uint64
	tb := table.New(&seq, 1000)
	src := &fakeSource{tables: map[string]*table.Table{"pictures": tb}, degraded: map[string]string{}}
	logBuf := &bytes.Buffer{}
	s := &Server{
		Log:     slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Src:     src,
		Seq:     &seq,
		RunID:   "run1",
		Version: "test",
		Started: time.Now(),
	}
	s.SetTokens(config.Tokens{token: "phototag"})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &harness{t: t, srv: s, src: src, tb: tb, ts: ts, log: logBuf}
}

func (h *harness) get(path, tok string) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.ts.URL+path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(body, &out)
	if out == nil {
		out = map[string]any{"_text": string(body)}
	}
	return resp.StatusCode, out
}

func (h *harness) changes(c string, extra string) (int, map[string]any) {
	return h.get("/changes?root=pictures&cursor="+c+extra, token)
}

func (h *harness) record(p string) {
	h.tb.Record(p, table.File, table.Changed, time.Now())
}

func paths(body map[string]any) []string {
	var out []string
	for _, c := range body["changes"].([]any) {
		out = append(out, c.(map[string]any)["path"].(string))
	}
	return out
}

func TestFirstPollResyncsThenChangesFlow(t *testing.T) {
	h := newHarness(t)
	h.record("old.jpg")
	code, body := h.changes("", "")
	if code != 200 || body["resync"] != true || body["reason"] != "no_cursor" {
		t.Fatalf("%d %v", code, body)
	}
	c := body["cursor"].(string)

	code, body = h.changes(c, "")
	if code != 200 || len(body["changes"].([]any)) != 0 || body["more"] != false {
		t.Fatalf("expected empty, got %d %v", code, body)
	}
	if body["cursor"] != c {
		t.Fatalf("cursor moved without changes: %v", body["cursor"])
	}

	h.record("a.jpg")
	h.record("b.jpg")
	_, body = h.changes(c, "")
	if fmt.Sprint(paths(body)) != "[a.jpg b.jpg]" {
		t.Fatalf("got %v", paths(body))
	}
	c2 := body["cursor"].(string)
	_, body = h.changes(c2, "")
	if len(paths(body)) != 0 {
		t.Fatalf("repeat poll returned %v", paths(body))
	}
	if !strings.Contains(h.log.String(), "who=phototag") {
		t.Error("token name not logged")
	}
}

func TestPaging(t *testing.T) {
	h := newHarness(t)
	_, body := h.changes("", "")
	c := body["cursor"].(string)
	for i := range 5 {
		h.record(fmt.Sprintf("%d.jpg", i))
	}
	var all []string
	for range 10 {
		_, body = h.changes(c, "&limit=2")
		all = append(all, paths(body)...)
		c = body["cursor"].(string)
		if body["more"] == false {
			break
		}
	}
	if fmt.Sprint(all) != "[0.jpg 1.jpg 2.jpg 3.jpg 4.jpg]" {
		t.Fatalf("got %v", all)
	}
}

func TestOtherRootsAdvanceHeadWithoutLosingChanges(t *testing.T) {
	h := newHarness(t)
	var other = table.New(h.srv.Seq, 1000)
	h.src.tables["other"] = other
	_, body := h.changes("", "")
	c := body["cursor"].(string)
	other.Record("x", table.File, table.Changed, time.Now())
	h.record("a.jpg")
	other.Record("y", table.File, table.Changed, time.Now())
	_, body = h.changes(c, "")
	if fmt.Sprint(paths(body)) != "[a.jpg]" {
		t.Fatalf("got %v", paths(body))
	}
	_, s, _ := cursor.Parse(body["cursor"].(string))
	if s != h.srv.Seq.Load() {
		t.Fatalf("cursor %d should reach head %d", s, h.srv.Seq.Load())
	}
}

func TestResyncReasons(t *testing.T) {
	h := newHarness(t)
	_, body := h.changes("", "")
	c := body["cursor"].(string)

	_, body = h.changes("otherrun.0", "")
	if body["reason"] != "restarted" {
		t.Fatalf("got %v", body)
	}

	// Lost events: a fresh sequence becomes the floor.
	h.tb.RaiseFloor(h.srv.Seq.Add(1))
	_, body = h.changes(c, "")
	if body["reason"] != "evicted" {
		t.Fatalf("got %v", body)
	}
	// The cursor handed out with the resync works: no resync loop.
	_, body = h.changes(body["cursor"].(string), "")
	if body["resync"] != nil {
		t.Fatalf("resync loop: %v", body)
	}

	h.src.degraded["pictures"] = "root missing"
	_, body = h.changes(c, "")
	if body["reason"] != "degraded" {
		t.Fatalf("got %v", body)
	}
}

func TestErrors(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		path string
		tok  string
		code int
	}{
		{"/changes?root=pictures", "", 401},
		{"/changes?root=pictures", "wrong-token-0123456789", 401},
		{"/status", "", 401},
		{"/changes", token, 400},
		{"/changes?root=nope", token, 404},
		{"/changes?root=pictures&cursor=garbage", token, 400},
		{"/changes?root=pictures&cursor=run1.999", token, 400},
		{"/changes?root=pictures&limit=0", token, 400},
		{"/changes?root=pictures&limit=20001", token, 400},
		{"/changes?root=pictures&limit=x", token, 400},
	} {
		code, body := h.get(tc.path, tc.tok)
		if code != tc.code {
			t.Errorf("%s: got %d %v, want %d", tc.path, code, body, tc.code)
		}
		if code != 200 && body["error"] == nil {
			t.Errorf("%s: no error message", tc.path)
		}
	}
}

func TestTokenReload(t *testing.T) {
	h := newHarness(t)
	h.srv.SetTokens(config.Tokens{"new-token-0123456789": "indexer"})
	if code, _ := h.get("/status", token); code != 401 {
		t.Fatal("old token should be rejected")
	}
	if code, _ := h.get("/status", "new-token-0123456789"); code != 200 {
		t.Fatal("new token should work")
	}
}

func TestStatusAndHealthz(t *testing.T) {
	h := newHarness(t)
	code, body := h.get("/status", token)
	if code != 200 || body["run_id"] != "run1" || len(body["roots"].([]any)) != 1 {
		t.Fatalf("%d %v", code, body)
	}
	code, body = h.get("/healthz", "")
	if code != 200 || body["_text"] != "ok\n" {
		t.Fatalf("%d %v", code, body)
	}
	h.src.degraded["pictures"] = "root missing"
	code, body = h.get("/healthz", "")
	if code != 503 || !strings.Contains(body["_text"].(string), "pictures: root missing") {
		t.Fatalf("%d %v", code, body)
	}
}
