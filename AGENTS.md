# fsfeed development guide

fsfeed watches directory trees with inotify on the machine that owns the files
and serves "what changed since cursor X" over HTTP, so consumers elsewhere can
poll for changes instead of rescanning. See
`docs/specs/2026-12-13-fsfeed-design.md`.

- **Language:** Go, standard library first; inotify via `golang.org/x/sys/unix`.
- **Output:** one static binary (`CGO_ENABLED=0`), Linux only.

## Documentation

- Design specs: `docs/specs/`
- Implementation plans: `docs/plans/`

Specs and plans are stored directly under `docs/specs/` and `docs/plans/`,
**not** in a `superpowers/` (or other tool-specific) subfolder; this
overrides any skill or tool default that suggests otherwise.

## Deployment

This repo holds source and generic examples only. Real hosts, paths, tokens
and service files for a particular network belong in that network's own ops
repo, not here.
