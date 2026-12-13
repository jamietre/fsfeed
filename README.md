# fsfeed

fsfeed watches directory trees with inotify, on the machine that owns the
files, and serves "what changed since cursor X" over HTTP. Services anywhere
on the network poll it every few minutes and act on the changed paths,
instead of rescanning everything.

It's for the common NAS setup: the files live on the NAS, the programs that
care about them (taggers, indexers, media scanners) run elsewhere and reach
the files over SMB or NFS, where inotify doesn't work. Only fsfeed runs on the
NAS: one static binary, no database, no broker, no container. It is small
and generic, so it rarely needs updating there.

Design: [`docs/specs/2026-12-13-fsfeed-design.md`](docs/specs/2026-12-13-fsfeed-design.md).

## How it works

- fsfeed watches each configured **root** recursively. Per root it keeps the
  **latest change for each path**: a file written 50 times between polls
  appears once.
- Every change gets a **sequence number**. A consumer keeps a **cursor** and
  asks for changes after it.
- When fsfeed can't say exactly what changed, it tells the consumer to
  **resync** (rescan the root) rather than miss anything. That happens when:
  - it restarted;
  - it forgot old changes to stay within its memory cap;
  - the kernel dropped events;
  - the root is missing or can't be fully watched.
- Changes are **hints**. Consumers check the file before acting on a change,
  and keep an occasional full rescan as a safety net.

## Build and install

Needs Go 1.27+. Linux only.

```bash
make build                      # bin/fsfeed for this machine
GOARCH=arm64 make build         # cross-compile (static, CGO disabled)
```

Then:

1. Copy `bin/fsfeed` to the host, for example `/usr/local/bin/fsfeed`.
2. Write `/etc/fsfeed/config.yaml`, starting from
   [`examples/config.yaml`](examples/config.yaml).
3. Write a tokens file (below).
4. Install [`examples/fsfeed.service`](examples/fsfeed.service).

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `listen` | `0.0.0.0:8095` | address to serve on |
| `tokens_file` | required | bearer tokens, see below |
| `max_entries` | `100000` | changes kept per root; beyond that the oldest are forgotten and consumers behind them resync |
| `roots[].name` | required | `[A-Za-z0-9._-]+`, used in the API |
| `roots[].path` | required | absolute path; roots must not overlap |
| `roots[].ignore_dirs` | NAS housekeeping list | directory names never watched; setting it replaces the default |
| `roots[].ignore_files` | none | base-name globs whose changes are dropped |

The default `ignore_dirs` list covers housekeeping directories that NAS
systems put inside shared folders: `@eaDir` (Synology thumbnails),
`#recycle`, `#snapshot`, `.SynologyWorkingDirectory`, `@tmp`, `.@__thumb` and
`@Recycle`.

**Tokens file:** one `name: token` per line, `#` comments allowed. Tokens
must be at least 16 characters, and the file must not be readable by group
or others (`chmod 600`). The name appears in logs. To change tokens, edit the
file and send `SIGHUP` (`systemctl reload fsfeed`); if the new file is
invalid, the old tokens stay in use.

```
# name: token
phototag: 3f0c9a7e5b2d4c18a6e1f0b9d8c7a6e5
```

## API

Every endpoint except `/healthz` needs `Authorization: Bearer <token>`.

### `GET /changes?root=<name>&cursor=<cursor>&limit=<n>`

The first poll has no cursor and gets a resync answer:

```console
$ curl -s -H "Authorization: Bearer $TOKEN" 'http://nas:8095/changes?root=pictures'
{"resync":true,"reason":"no_cursor","cursor":"qk4m2x7a.18230"}
```

Rescan the root, keep the cursor, and poll with it later:

```console
$ curl -s -H "Authorization: Bearer $TOKEN" 'http://nas:8095/changes?root=pictures&cursor=qk4m2x7a.18230'
{"cursor":"qk4m2x7a.18234","more":false,"changes":[
  {"path":"2024/06/IMG_1234.jpg","type":"file","op":"changed","seq":18231,"at":"2026-12-13T21:04:11Z"},
  {"path":"2024/07","type":"dir","op":"changed","seq":18232,"at":"2026-12-13T21:04:12Z"},
  {"path":"old/IMG_0001.jpg","type":"file","op":"removed","seq":18234,"at":"2026-12-13T21:05:40Z"}]}
```

| `type` | `op` | Meaning | What the consumer does |
|---|---|---|---|
| `file` | `changed` | written and closed, or moved in | check the file and process it if new or changed |
| `file` | `removed` | deleted or moved away | forget it |
| `dir` | `changed` | a directory appeared (created or moved in) | rescan that subtree |
| `dir` | `removed` | a directory and everything under it went away | forget the subtree |

Details:

- Paths are relative to the root, with `/` separators.
- A rename shows up as `removed` for the old path plus `changed` for the new
  one.
- Changing permissions or timestamps alone isn't reported. Neither is opening
  or reading a file.
- **`limit`** defaults to 5000 (maximum 20000).
- **`more: true`** means call again straight away with the returned cursor.

A **resync** answer looks like the first-poll one: rescan the root, then
continue from the cursor it returns. `reason` is for logs:

| `reason` | Cause |
|---|---|
| `no_cursor` | first poll |
| `restarted` | the cursor is from before fsfeed restarted |
| `evicted` | the cursor is older than the changes fsfeed still holds (memory cap, or the kernel dropped events) |
| `degraded` | the root isn't fully watched right now (missing, unmounted, watch limit); you'll get this on every poll until it recovers |

Errors are JSON `{"error": "..."}`:

- `400` for a missing root, a malformed cursor or a bad limit;
- `401` for a missing or wrong token;
- `404` for an unknown root.

### `GET /status`

Version, run id, head sequence, uptime, the overflow count, and per root:
watched directories, entries held, floor, and degraded state with its reason.

### `GET /healthz`

No token. `200 ok` when every root is fully watched; otherwise `503` with one
line per problem. Suitable for uptime monitoring.

## Writing a consumer

Keep one cursor per root, stored durably, and on each poll:

1. `GET /changes?root=R&cursor=C`, with no cursor the first time.
2. On `resync`: rescan root R, then save the returned cursor.
3. Otherwise handle each change as in the table above.
4. Save the returned cursor **after** handling the changes. A crash
   mid-batch then repeats the batch instead of skipping it, so handling must
   be safe to repeat.
5. If `more` is true, poll again at once; otherwise wait (minutes are fine).

Also:

- Keep a slow full rescan (say daily or weekly) anyway.
- Changes your consumer makes itself, such as writing metadata into a file,
  come back on the next poll. Recognise them, for example by remembering the
  size and mtime you saw after your own write.

## Operations

- **inotify watches:** fsfeed uses one per watched directory. Check the limit
  with `cat /proc/sys/fs/inotify/max_user_watches`, and raise it with
  `sysctl fs.inotify.max_user_watches=...` if a tree has more directories than
  that. When the limit is reached the root is reported `degraded` and fsfeed
  retries every 10 minutes.
- **Permissions:** run fsfeed as a user that can list the trees. It never
  reads file contents or writes anything.
- **Missing roots:** a root that doesn't exist yet (an unmounted volume, say)
  is reported `degraded` and retried every minute. When it appears, consumers
  resync once.
- **Monitoring:** point an uptime checker at `/healthz`.
- **Logs:** JSON on stdout. Set `--log-level debug` to see every poll.

### Synology DSM

DSM runs systemd, but updates reset `/etc`, which can remove a unit installed
in `/etc/systemd/system`. Keep the binary, config, tokens file and unit file
on a data volume, and have a boot-time task (Control Panel → Task Scheduler →
Triggered task → Boot-up) copy the unit into place and run
`systemctl daemon-reload && systemctl enable --now fsfeed`.

Shared folders on DSM contain `@eaDir` directories full of thumbnails. The
default `ignore_dirs` already skips them.

## Development

```bash
make check    # gofmt, go vet, go test -race
```

The watcher tests use real inotify on temporary directories, so they need
Linux.
