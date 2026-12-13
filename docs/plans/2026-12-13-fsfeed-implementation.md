# fsfeed: implementation plan

Spec: `docs/specs/2026-12-13-fsfeed-design.md`.

Module `github.com/jamietre/fsfeed`, Go 1.27. Dependencies are limited to
`golang.org/x/sys/unix` (inotify) and `gopkg.in/yaml.v3` (config); everything
else comes from the standard library, including `log/slog` for logging and
`net/http` for the API.

Every task ends with `gofmt -l .` empty, `go vet ./...` clean, `go test ./...`
passing (`-race` for the watcher and HTTP packages), and a commit.

## Layout

```
cmd/fsfeed/         main: flags, wiring, signals
internal/config/    YAML config, defaults, validation, tokens file
internal/table/     per-root change table, sequence, floor, eviction
internal/cursor/    run id, cursor encode/parse
internal/ignore/    ignore_dirs / ignore_files matching
internal/watch/     inotify: recursive watches, event translation, degraded state
internal/api/       HTTP handlers, auth
examples/           config.yaml, fsfeed.service
```

## Task 0: scaffold

- `go.mod`, `cmd/fsfeed/main.go` printing its version, `.gitignore`.
- `Makefile`:
  - `build`: `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe)"`
    into `bin/fsfeed`, honouring `GOOS`/`GOARCH`;
  - `test`: `go test -race ./...`;
  - `check`: gofmt + vet + test.
- README stub pointing at the spec.

## Task 1: config

- Parse the YAML from the spec: `listen` (default `0.0.0.0:8095`), `tokens_file`,
  `max_entries` (default 100000), and `roots` with `name`, `path`,
  `ignore_dirs` (replaces the default list when set) and `ignore_files`
  (globs, added).
- Validation:
  - root names: non-empty, unique, `[A-Za-z0-9._-]+`;
  - paths absolute;
  - globs valid (`path.Match` on a test string);
  - `max_entries` ≥ 1000.
  - A missing root path is *not* a config error; it degrades the root at
    runtime.
- Tokens file: `name: token` per line, `#` comments, blank lines ignored.
  - Rejected: duplicate names or tokens, tokens under 16 characters, a file
    readable by group or others.
- **Tests:** defaults; every validation error; the token file format and
  permission check.

## Task 2: cursor and ignore

- `cursor`:
  - `NewRunID()` gives 8 random base32 characters;
  - `Format(run, seq)` and `Parse(s) (run, seq, error)`.
- `ignore`: a `Matcher` built from a root's settings.
  - `Dir(name) bool` matches a single path component exactly.
  - `File(name) bool` matches globs against the base name.
- **Tests:** round trip; malformed cursors; the default dir list; globs.

## Task 3: change table

`table.Table` (one per root; safe for concurrent use; a shared
`*atomic.Uint64` sequence owned by main):

- **`Record(path, typ, op, at)`:**
  - takes the next sequence and replaces any entry for that path;
  - `dir removed` also deletes entries under `path/`;
  - evicts the lowest sequences beyond `max_entries` and raises the floor to
    the highest evicted.
- **`Since(seq, limit) (changes, last, more)`:** entries with sequence > `seq`
  in order.
  - Internally: a map from path to entry plus a min-ordered index (a skip list
    or a slice re-sorted lazily). Pick whichever stays O(log n) for
    `Record`/evict and O(k) for paging; a B-tree-ish ordered map keyed by
    sequence is fine.
- `RaiseFloor(seq)` for overflow; `Floor()`, `Len()`.
- **Tests:**
  - coalescing gives a new sequence;
  - order and paging with `more`;
  - eviction raises the floor;
  - `dir removed` drops descendants but not siblings with the same prefix
    (`a/b` vs `a/bc`);
  - concurrent `Record` and `Since` under `-race`.

## Task 4: inotify watcher

`watch.Watcher` per process (one inotify fd), with roots registered on it:

- **Startup:** walk each root (skipping ignored directories) and
  `inotify_add_watch` each directory with
  `IN_CLOSE_WRITE|IN_MOVED_TO|IN_MOVED_FROM|IN_CREATE|IN_DELETE|IN_DELETE_SELF|IN_MOVE_SELF|IN_ONLYDIR`
  for directories.
  - A map from watch descriptor to (root, relative dir) resolves event paths.
- **Reading:** one goroutine reads the fd (blocking read plus an eventfd or
  pipe to stop it, or a non-blocking read with `unix.Poll`) and parses the
  `InotifyEvent` records.
- **Translation** (spec table):
  - file `CLOSE_WRITE`/`MOVED_TO` → changed; `DELETE`/`MOVED_FROM` → removed;
  - dir `CREATE`/`MOVED_TO` → add watches recursively, then record
    `dir changed`;
  - dir `DELETE`/`MOVED_FROM` → drop the watch descriptors under it, record
    `dir removed`;
  - ignored names dropped before any of this.
  - The race where a file is created in a new directory before its watch
    exists is covered by the `dir changed` record (consumers rescan it).
- **`IN_Q_OVERFLOW`:** `RaiseFloor(head)` on every root, overflow counter,
  warn log.
- **Root `DELETE_SELF`/`MOVE_SELF`/`IN_UNMOUNT`/`IN_IGNORED` on the root's own
  watch descriptor:** mark degraded (reason), drop its watch descriptors, and
  start the retry loop.
- **`ENOSPC` from `add_watch`:** mark degraded ("watch limit"), keep what is
  watched, retry the full walk every 10 minutes.
- **A missing root at startup:** degraded, retried every minute.
- **On recovery:** clear the degraded flag and `RaiseFloor(head)`, so anyone
  polling during the outage resyncs once more.
- `Status()` per root: dirs watched, degraded and reason.
- **Integration tests** (temp dirs, real inotify):
  - write and close a file → `file changed`;
  - rename within a root → removed and changed;
  - delete a file;
  - `mkdir -p a/b && touch a/b/x` quickly → at least `dir changed a`;
  - move a directory in from outside the root → `dir changed`;
  - move it out → `dir removed`, and its watches are gone (a later write
    inside it produces nothing);
  - `@eaDir` contents ignored;
  - removing the root → degraded; recreating it → recovered.
  - Overflow can't be triggered reliably; unit-test the handler by calling it.

## Task 5: HTTP API

- `GET /changes`:
  - the parameters, the resync rules and the response shapes exactly as in
    the spec;
  - `limit` default 5000, maximum 20000.
- `GET /status`, `GET /healthz` (no auth).
- **Auth:**
  - constant-time comparison against every token;
  - the token's name goes into the request log;
  - `401` with `WWW-Authenticate: Bearer`.
- `400`/`404` as specified; JSON errors `{"error": "..."}`.
- **Tests (`httptest`):**
  - each resync reason;
  - paging until `more=false`;
  - unknown root;
  - bad cursor;
  - no token, wrong token, and token names logged;
  - `/healthz` 503 when a root is degraded.

## Task 6: main

- Flags: `--config` (default `/etc/fsfeed/config.yaml`), `--version`,
  `--log-level`.
- Wiring: load the config and tokens, build the tables and the watcher, serve
  HTTP.
- `SIGHUP` reloads the tokens file; a reload that fails keeps the old tokens
  and logs an error.
- `SIGTERM`/`SIGINT`: graceful HTTP shutdown, close inotify.
- Startup log: version, run id, roots with their watched-directory counts.
- **Test:** start the binary on a temp config (`go test` builds it), poll
  `/changes`, touch a file, poll again.

## Task 7: docs and examples

- README:
  - what it is and why (short);
  - install (build, copy);
  - the config reference;
  - the API with `curl` examples;
  - the consumer guide (from the spec);
  - operations: inotify limits, running as a non-root reader, `/healthz` for
    monitoring;
  - a NAS section: Synology's `/etc` reset on DSM updates and reinstalling the
    unit from a boot task.
- `examples/config.yaml`, `examples/fsfeed.service` (hardened:
  `NoNewPrivileges`, `ProtectSystem=strict`, `ReadOnlyPaths` for the roots,
  `User=`).
- Then publish the repo on GitHub (public, `jamietre/fsfeed`).

## Task 8: deployment on synology1 (homelab repo, separate)

- Build `bin/fsfeed` for `linux/amd64` on a workstation.
- New `SECTION fsfeed` in `synology1/deploy.conf`, which:
  - copies the binary, config and unit into jamiet's home;
  - installs the unit with an install script (the same pattern as
    `install-pulse-agent-service.sh`);
  - re-runs that install from `startup.sh` after DSM updates.
- Root: `pictures` → `/volume1/data/pictures`.
- The tokens file lives on the host only (mode 600), never in git; the
  consumer's token goes in its own host-only env.
- The service runs as a user with read access to the share, not root, if DSM
  allows a systemd unit to do that cleanly; otherwise root with a hardened
  unit, and the reason written down.
- Monitoring: `/healthz` in Uptime Kuma.
- **Verify:** polling from music3, touching a file through SMB, seeing the
  change.

## Task 9: phototag subscriber (phototag repo, separate)

- `[service.changes]` config: `url`, `token_env` (the token comes from the
  environment, not the TOML), `interval_secs` (300), and `roots`
  (fsfeed root → phototag root).
- A poller task in `--serve`; the cursor is stored in phototag's `settings`
  table, per root.
  - Handling as in the spec's consumer guide, using new
    `Service::scan_path` and `Service::scan_subtree`.
  - Handles `more`; backs off on errors and shows them on the dashboard
    ("change feed: last poll 3 min ago, ok").
- When configured, the default full-scan interval becomes weekly.
- **Tests:**
  - a fake fsfeed server: changed file → indexed, dir changed → subtree
    scanned, removed → pruned, resync → root scanned;
  - the cursor survives a restart;
  - a crash mid-batch replays the batch.
