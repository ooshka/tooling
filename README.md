# tooling

Personal command-line tools, written in Go, in one module
(`github.com/ooshka/tooling`). Each tool is a standalone CLI that owns its data
and logic; editors, terminal workspaces and agent skills are thin clients that
call it.

| Tool | What |
| --- | --- |
| [`revai`](cmd/revai/README.md) | Local PR review workspace shared by a developer and an AI agent |

## Layout

```
cmd/<tool>/         main package, plus the tool's README
internal/<tool>/    the tool's packages
internal/<shared>/  packages used by more than one tool
scripts/shim        rebuilding entry point for every tool
bin/                build output (ignored)
```

## Install

```sh
make install   # link ~/.local/bin/<tool> -> scripts/shim for each cmd/<tool>
```

Running a tool goes through `scripts/shim`, which rebuilds `bin/<tool>` when any
source under `cmd/` or `internal/`, or `go.mod`, is newer than the binary. An
edit, `git pull` or branch switch takes effect on the next run with no build
step. `make install` is only needed when a tool is added.

```sh
make test      # vet and run all tests
make build     # build every tool into bin/
```

Requires Go 1.22 or later.

## Adding a tool

1. Create `cmd/<name>/main.go` and its packages under `internal/<name>/`.
2. Run `make install` to put `<name>` on PATH.
