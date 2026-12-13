# fsfeed: design

**Status:** agreed, 2026-12-13

## Problem

Services that act on files (taggers, indexers, media scanners) need to know
what changed in a directory tree. Two common answers both hurt when the files
live on a NAS and the services run elsewhere:

- **Watching the share over the network.** inotify doesn't see changes made by
  other clients of an SMB or NFS share, so remote watchers miss almost
  everything.
- **Running every consumer on the NAS.** Each consumer then has to be built,
  shipped and kept running on the NAS, which is usually the hardest place to
  deploy to.

fsfeed runs on the machine that owns the files and does only one thing: it
records which paths changed. Consumers anywhere on the network poll it now and
then and ask "what changed since I last asked?". The NAS side is small and
generic, so it rarely needs redeploying.

## Goals

- Tell consumers which paths under a configured root changed, without them
  having to scan the whole tree.
- Never lose a change silently. If fsfeed can't say exactly what changed (it
  restarted, its memory filled, the kernel dropped events), it says so and the
  consumer rescans.
- Be cheap to run on a small NAS: one static binary, little memory, no
  database, no broker.
- Be easy to consume: plain HTTP and JSON, debuggable with `curl`.

## Non-goals (v1)

- **Push or real-time delivery.** Consumers poll. Minutes of delay are fine.
- **Keeping changes across restarts.** A restart tells every consumer to
  rescan. (This could be added later, see "Possible later work".)
- **File contents or metadata.** fsfeed reports paths only; consumers read the
  files themselves (over SMB, NFS or locally).
- **Platforms other than Linux.** It uses inotify directly.
- **An MQTT or webhook bridge.** One could be built on top of the API without
  changing fsfeed.

## Concepts

- **Root:** a named directory tree to watch, such as `pictures` →
  `/volume1/data/pictures`. Consumers only ever see root names and paths
  relative to the root, never absolute paths on the NAS.
- **Change table:** per root, the latest change for each path that changed,
  with the sequence number of that change. A path changed 50 times between
  polls appears once.
- **Sequence number:** a counter shared by all roots that goes up with every
  recorded change.
- **Run id:** random, chosen at startup. Sequence numbers only mean something
  within one run.
- **Cursor:** `<run id>.<sequence>`, opaque to consumers. It means "I've seen
  everything up to here".
- **Floor:** per root, the lowest cursor sequence fsfeed can still answer
  for. A cursor below the floor can't be served exactly, so the answer is
  "rescan".
  - Eviction sets the floor to the highest evicted sequence: a consumer at
    exactly that sequence had already seen it.
  - Lost events (overflow, a root coming back) set the floor to a freshly
    taken sequence number. Every cursor issued before the loss is below it,
    and the cursor handed out with the rescan answer is not, so the consumer
    rescans once rather than on every poll.

## API

All endpoints need `Authorization: Bearer <token>`, except `/healthz`.

### `GET /changes?root=<name>&cursor=<cursor>&limit=<n>`

Returns the changes after `cursor`, in sequence order, at most `limit` of them
(default 5000, maximum 20000).

```json
{
  "cursor": "k3f9a2.18234",
  "more": false,
  "changes": [
    {"path": "2024/06/IMG_1234.jpg", "type": "file", "op": "changed", "seq": 18230, "at": "2026-12-13T21:04:11Z"},
    {"path": "2024/07",              "type": "dir",  "op": "changed", "seq": 18231, "at": "2026-12-13T21:04:12Z"},
    {"path": "old/IMG_0001.jpg",     "type": "file", "op": "removed", "seq": 18234, "at": "2026-12-13T21:05:40Z"}
  ]
}
```

- **`path`** is relative to the root, with `/` separators.
- **`op`:**
  - `changed`: the path exists, or existed when fsfeed recorded the change.
  - `removed`: it was deleted or moved away.
- **`type`:**
  - `file`: a single file.
  - `dir` + `changed`: a directory appeared (created, or moved in). Its
    contents may never have produced events of their own, so the consumer
    treats it as "rescan this subtree".
  - `dir` + `removed`: the whole subtree is gone.
- **`cursor`** is where the next request should start: the last returned
  sequence when `more` is true, otherwise the current head.
- **`more: true`** means call again straight away with the new cursor.

**Consumers must treat changes as hints.** By the time a consumer reads one,
the path may have changed again or vanished, so it always checks the file
itself before acting.

The request is answered with a resync instead when:

- there is no `cursor` (a consumer's first poll);
- the cursor's run id isn't this run's (fsfeed restarted);
- the cursor's sequence is below the root's floor;
- the root's watch is degraded (see "Failure handling").

```json
{"resync": true, "reason": "restarted", "cursor": "k3f9a2.18234"}
```

The consumer rescans the root, then continues from the returned cursor.
Changes made during the rescan get higher sequence numbers, so the next poll
returns them; seeing a path both in the rescan and as a change does no harm.
`reason` is one of `no_cursor`, `restarted`, `evicted`, `overflow` or
`degraded`, and is for logs only.

Errors: `400` for a malformed cursor or limit, `401` for a missing or wrong
token, `404` for an unknown root.

### `GET /status`

Per root: path, watched directory count, change-table size, floor, degraded
flag and reason. Also: run id, head sequence, uptime, overflow count and
version. For people and monitoring, not for consumers' logic.

### `GET /healthz`

`200 ok` when every root is watched and not degraded, otherwise `503` with the
reason. No token, so it can be used for health checks and uptime monitoring.

## Watching

- **inotify, via `golang.org/x/sys/unix`, not a portable library.** fsfeed
  needs `IN_CLOSE_WRITE`, move cookies and `IN_Q_OVERFLOW`, which the portable
  libraries hide or don't expose.
- **Recursive:** at startup fsfeed walks each root and adds a watch to every
  directory. A directory created or moved in later gets watches for itself and
  its subdirectories, and is recorded as one `dir changed` entry.
- **File events:**

  | inotify event     | Recorded as     |
  |-------------------|-----------------|
  | `IN_CLOSE_WRITE`  | `file changed`  |
  | `IN_MOVED_TO`     | `file changed`  |
  | `IN_DELETE`       | `file removed`  |
  | `IN_MOVED_FROM`   | `file removed`  |
  | `IN_ATTRIB`       | ignored         |

  `IN_CLOSE_WRITE` fires when a writer closes the file, so a file still being
  copied isn't reported half-written. `IN_MODIFY` is not used.
- **Directory events:**
  - Created or moved in: recorded as `dir changed`, plus watches added.
  - Deleted or moved away: recorded as `dir removed`, and the watches are
    dropped.
- **Renames:** a rename within a root shows up as `removed` for the old path
  and `changed` for the new one. fsfeed doesn't pair them (no "moved" op);
  consumers that care about moves can match on content.
- **Ignored paths:** directory names matching the ignore list are skipped
  entirely: not watched, no events. The default list is Synology's and other
  NAS housekeeping: `@eaDir`, `#recycle`, `#snapshot`,
  `.SynologyWorkingDirectory`, `@tmp`, `.@__thumb`, `@Recycle`. File name
  globs can be ignored too (default: none). The list is configurable per root.
- **Coalescing:** recording a change for a path replaces its previous entry
  and gives it a new sequence number. A `dir removed` also deletes entries
  under that directory, since the consumer drops the whole subtree anyway.

## Memory and eviction

- Each root's change table is capped (default 100,000 entries, about 20 MB at
  typical path lengths).
- When the cap is exceeded, the oldest entries are evicted and the floor rises
  to the highest evicted sequence. A consumer whose cursor is now below the
  floor gets `resync: evicted`.
- The cap only matters when a lot changes between polls: copying 100,000+
  photos at once, or a consumer that has been off for a long time. Both are
  cases where a rescan is reasonable.

## Failure handling

| Situation | What fsfeed does | What the consumer sees |
|---|---|---|
| fsfeed restarts | new run id | `resync: restarted` |
| inotify queue overflow (`IN_Q_OVERFLOW`) | raises every root's floor to the current head, counts the overflow | `resync: overflow` |
| watch limit reached (`ENOSPC` on add) | marks the root degraded, logs, retries adding watches every 10 minutes | `resync: degraded` on every poll until fixed; `/healthz` 503 |
| a root is missing at startup (share not mounted) | marks it degraded, retries every minute | as above |
| a root disappears while running (`IN_DELETE_SELF`/`IN_UNMOUNT`) | marks it degraded, retries | as above |

For a degraded root, consumers rescan on each poll (or back off) until it
recovers; the rescan tells them, for example, that a share is unmounted.

## Configuration

A YAML file (`--config`, default `/etc/fsfeed/config.yaml`):

```yaml
listen: "0.0.0.0:8095"
tokens_file: /etc/fsfeed/tokens     # one "name: token" per line, mode 600
max_entries: 100000                 # per root
roots:
  - name: pictures
    path: /volume1/data/pictures
    # ignore_dirs replaces the default list; ignore_files adds globs
    # ignore_dirs: ["@eaDir", "#recycle"]
    # ignore_files: ["*.tmp", "*_exiftool_tmp"]
```

- **Tokens:** read at startup and on `SIGHUP`. Each token has a name, used in
  logs to say who polled.
- **Logging:** JSON to stdout: startup, roots, degraded/recovered, overflows,
  and one line per poll at debug level.

## Security

- Read-only: fsfeed never opens files for reading or writing, and reports names
  only.
- Names can still be private (folder names, photo names), hence tokens. Deploy
  it LAN-only; it has no TLS of its own, and anything beyond the LAN should go
  through a reverse proxy.
- It needs read and execute permission on the directories it watches, nothing
  else. It should run as an unprivileged user that can read the trees.

## Deployment

- One static binary (`CGO_ENABLED=0`; `make build` for the host,
  `GOARCH=arm64 make build` etc. to cross-compile), a systemd unit, and a
  config file. No container needed, which suits
  NAS systems where containers are awkward.
- The README covers:
  - raising `fs.inotify.max_user_watches` if needed (one watch per directory);
  - running as a non-root user that can read the trees;
  - on a Synology, `/etc` being reset by DSM updates, so the unit should be
    reinstalled by a boot-time script.

## Consumer guide

A consumer keeps one cursor per root, durably, and on each poll:

1. `GET /changes?root=R&cursor=C` (no cursor the first time).
2. On `resync`: rescan root R, then save the returned cursor.
3. Otherwise, for each change:
   - `file changed`: stat the file and process it if it's new or changed.
   - `file removed`: forget it.
   - `dir changed`: rescan that subtree.
   - `dir removed`: forget everything under it.
4. Save the returned cursor **after** handling the changes, so a crash
   mid-batch repeats the batch rather than skipping it.
5. If `more`, poll again at once; otherwise wait for the poll interval.

Keep a slow periodic full rescan (say daily) as a safety net anyway.

Changes a consumer makes itself, such as writing metadata into a photo, come
back on the next poll. Consumers should recognise their own writes, for
example by comparing size and mtime with what they recorded after writing.

### First consumer: phototag-watch

phototag's `--serve` gets an optional `[service.changes]` section: fsfeed URL,
token, poll interval (default 300 s), and a mapping from fsfeed roots to
phototag roots. The cursor lives in phototag's index (`settings` table).

Changes map onto the scanner:

- `file changed` → the per-file check (size and mtime compared with the
  index, then read keywords).
- `dir changed` → scan that subtree.
- `removed` → drop the file or subtree from the index.
- `resync` → scan the root.

When fsfeed is configured, phototag's scheduled full rescan can drop to
weekly. phototag already ignores changes caused by its own writes (it records
size and mtime after writing), and will share fsfeed's default list of NAS
housekeeping directories to ignore.

## Testing

- **Unit:**
  - change table: coalescing, sequence order, paging, eviction and the floor,
    `dir removed` dropping descendants;
  - cursor parsing;
  - ignore matching.
- **Integration** (real inotify on temp directories):
  - create, write, rename and delete files, and create, move and delete
    directories, then check the `/changes` output;
  - a directory created and filled before its watch exists comes out as
    `dir changed`;
  - `resync` for no cursor, a restart, eviction and a missing root;
  - recovery when a missing root appears.
- **HTTP:** auth, status codes, `limit` paging with `more`.

## Possible later work

- **Keep changes across restarts:** save the table and floor to a file on
  clean shutdown, and periodically, so a restart only forces a rescan if it
  crashed.
- An MQTT or webhook bridge as a separate consumer.
- Per-token root permissions.
- A `GET /changes` long-poll option (`wait=60s`) if a consumer ever wants
  faster updates.
- Taking over the inotify part of an existing media-scan trigger service.

## Decisions

1. **Port:** 8095 by default.
2. **`IN_ATTRIB`:** ignored, with no option for now; permission- and
   timestamp-only changes aren't reported.
3. **Releases:** build from source only for v1; no release artefacts or
   Actions. Deployments build the binary and copy it over.
