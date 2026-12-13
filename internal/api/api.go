// Package api serves /changes, /status and /healthz.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jamietre/fsfeed/internal/config"
	"github.com/jamietre/fsfeed/internal/cursor"
	"github.com/jamietre/fsfeed/internal/table"
	"github.com/jamietre/fsfeed/internal/watch"
)

const (
	DefaultLimit = 5000
	MaxLimit     = 20000
)

// Source is what the API reads: the watcher in production.
type Source interface {
	Table(root string) *table.Table
	Degraded(root string) (bool, string)
	Status() []watch.RootStatus
	Overflows() uint64
}

// Server holds the API's state. Tokens can be swapped at runtime (SIGHUP).
type Server struct {
	Log     *slog.Logger
	Src     Source
	Seq     *atomic.Uint64
	RunID   string
	Version string
	Started time.Time
	tokens  atomic.Pointer[config.Tokens]
}

// SetTokens replaces the accepted tokens.
func (s *Server) SetTokens(t config.Tokens) { s.tokens.Store(&t) }

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /changes", s.auth(s.changes))
	mux.HandleFunc("GET /status", s.auth(s.status))
	mux.HandleFunc("GET /healthz", s.healthz)
	return mux
}

type ctxName struct{}

// auth checks the bearer token in constant time against every token and
// passes the holder's name on for logging.
func (s *Server) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name := ""
		if ok && got != "" {
			if t := s.tokens.Load(); t != nil {
				for tok, n := range *t {
					if subtle.ConstantTimeCompare([]byte(tok), []byte(got)) == 1 {
						name = n
					}
				}
			}
		}
		if name == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fsfeed"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		next(w, r, name)
	}
}

type changesResponse struct {
	Cursor  string         `json:"cursor"`
	More    bool           `json:"more"`
	Changes []table.Change `json:"changes"`
}

type resyncResponse struct {
	Resync bool   `json:"resync"`
	Reason string `json:"reason"`
	Cursor string `json:"cursor"`
}

func (s *Server) changes(w http.ResponseWriter, r *http.Request, who string) {
	q := r.URL.Query()
	root := q.Get("root")
	if root == "" {
		writeError(w, http.StatusBadRequest, "root is required")
		return
	}
	tb := s.Src.Table(root)
	if tb == nil {
		writeError(w, http.StatusNotFound, "unknown root")
		return
	}
	limit := DefaultLimit
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > MaxLimit {
			writeError(w, http.StatusBadRequest, "limit must be 1 to "+strconv.Itoa(MaxLimit))
			return
		}
		limit = n
	}

	// Read the head before the table: anything recorded after this read has
	// a higher sequence than the cursor handed out, so it can't be skipped.
	head := s.Seq.Load()
	resync := func(reason string) {
		s.Log.Info("resync", "who", who, "root", root, "reason", reason)
		writeJSON(w, http.StatusOK, resyncResponse{Resync: true, Reason: reason, Cursor: cursor.Format(s.RunID, head)})
	}

	if degraded, _ := s.Src.Degraded(root); degraded {
		resync("degraded")
		return
	}
	c := q.Get("cursor")
	if c == "" {
		resync("no_cursor")
		return
	}
	run, seq, err := cursor.Parse(c)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if run != s.RunID {
		resync("restarted")
		return
	}
	if seq > head {
		writeError(w, http.StatusBadRequest, "cursor is ahead of this server")
		return
	}
	if seq < tb.Floor() {
		resync("evicted")
		return
	}

	changes, more := tb.Since(seq, limit)
	next := head
	if n := len(changes); n > 0 && (more || changes[n-1].Seq > next) {
		next = changes[n-1].Seq
	}
	if changes == nil {
		changes = []table.Change{}
	}
	s.Log.Debug("poll", "who", who, "root", root, "changes", len(changes), "more", more)
	writeJSON(w, http.StatusOK, changesResponse{Cursor: cursor.Format(s.RunID, next), More: more, Changes: changes})
}

type statusResponse struct {
	Version   string             `json:"version"`
	RunID     string             `json:"run_id"`
	Head      uint64             `json:"head"`
	UptimeS   int64              `json:"uptime_s"`
	Overflows uint64             `json:"overflows"`
	Roots     []watch.RootStatus `json:"roots"`
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, _ string) {
	writeJSON(w, http.StatusOK, statusResponse{
		Version:   s.Version,
		RunID:     s.RunID,
		Head:      s.Seq.Load(),
		UptimeS:   int64(time.Since(s.Started).Seconds()),
		Overflows: s.Src.Overflows(),
		Roots:     s.Src.Status(),
	})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	var bad []string
	for _, st := range s.Src.Status() {
		if st.Degraded {
			bad = append(bad, st.Name+": "+st.Reason)
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if len(bad) > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(strings.Join(bad, "\n") + "\n"))
		return
	}
	w.Write([]byte("ok\n"))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
