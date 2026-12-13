package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func poll(t *testing.T, addr, tok, cur string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+addr+"/changes?root=pictures&cursor="+cur, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %v", resp.StatusCode, out)
	}
	return out
}

func TestEndToEnd(t *testing.T) {
	dir := t.TempDir()
	photos := filepath.Join(dir, "photos")
	os.Mkdir(photos, 0o755)
	tokens := filepath.Join(dir, "tokens")
	os.WriteFile(tokens, []byte("test: test-token-0123456789\n"), 0o600)
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte(fmt.Sprintf(
		"listen: 127.0.0.1:0\ntokens_file: %s\nroots:\n  - name: pictures\n    path: %s\n", tokens, photos)), 0o644)

	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan string, 1)
	errc := make(chan error, 1)
	logs := &syncBuf{}
	go func() {
		errc <- run(ctx, []string{"--config", cfg, "--log-level", "debug"}, logs, func(a string) { addrc <- a })
	}()
	var addr string
	select {
	case addr = <-addrc:
	case err := <-errc:
		t.Fatalf("run exited: %v\n%s", err, logs.String())
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}

	first := poll(t, addr, "test-token-0123456789", "")
	if first["resync"] != true {
		t.Fatalf("first poll: %v", first)
	}
	cur := first["cursor"].(string)
	os.WriteFile(filepath.Join(photos, "a.jpg"), []byte("x"), 0o644)

	var got []any
	deadline := time.Now().Add(3 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		got = poll(t, addr, "test-token-0123456789", cur)["changes"].([]any)
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 1 || got[0].(map[string]any)["path"] != "a.jpg" {
		t.Fatalf("changes: %v", got)
	}

	// SIGHUP reloads tokens (a bad file keeps the old ones).
	os.WriteFile(tokens, []byte("test: other-token-0123456789\n"), 0o600)
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	deadline = time.Now().Add(3 * time.Second)
	for !strings.Contains(logs.String(), "tokens reloaded") {
		if time.Now().After(deadline) {
			t.Fatalf("tokens not reloaded:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	poll(t, addr, "other-token-0123456789", cur)

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not shut down")
	}
	for _, want := range []string{`"msg":"starting"`, `"run_id"`, `"msg":"watching root"`, `"msg":"shutting down"`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %s", want)
		}
	}
}

func TestConfigErrorsAreReported(t *testing.T) {
	err := run(context.Background(), []string{"--config", "/nonexistent.yaml"}, &bytes.Buffer{}, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--version"}, &out, nil); err != nil || out.String() != "dev\n" {
		t.Fatalf("version: %q %v", out.String(), err)
	}
}
