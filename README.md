# fsfeed

Watches directory trees with inotify on the machine that owns the files
(typically a NAS) and serves "what changed since cursor X" over HTTP, so
services elsewhere can poll for changes every few minutes instead of
rescanning everything.

Status: in development. See `docs/specs/2026-12-13-fsfeed-design.md`.
