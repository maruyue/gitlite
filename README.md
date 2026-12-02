# gitlite

**SVN-style GitHub client with a lazy FUSE working copy.**

[简体中文](README.zh-CN.md)

No `clone` / `push` / `pull`, no local `.git`. Commits are created directly on
GitHub through the Git Data API. The working copy is a FUSE mount; file content
is downloaded only when it is read.

## How it works

- **lower** — a GitHub commit tree plus a content-addressed blob cache; files you
  never read stay on GitHub.
- **upper** — SQLite stores edits, deletions, and three-way conflict content; the
  first write triggers copy-up.
- **commit** — `blobs → tree (base_tree) → commit → ref`. GitHub rejects
  out-of-date (non-fast-forward) updates.
- **history** — `log` / `list` / `cat` query GitHub directly.
- **no git CLI** — pure FUSE + GitHub REST; the only external commands are daemon
  re-exec and `fusermount3`.

## Requirements

- Linux with FUSE 3 (`/dev/fuse`, `fusermount3`)
- Go 1.26+ to build
- GitHub token for private repos and commits; public read-only needs none

## Build

```bash
git clone https://github.com/maruyue/gitlite.git
cd gitlite
./build.sh
```

## Use

```bash
export GITLITE_TOKEN=ghp_xxx        # optional for public read-only
mkdir -p ~/mnt/repo
./gitlite mount --repo owner/name --dir ~/mnt/repo --branch main

cd ~/mnt/repo
gitlite status
gitlite diff
gitlite commit -m "edit"
gitlite update
gitlite log -v
gitlite unmount
```

Inside a mount, `--repo` and `-d` are inferred. From another directory, pass the
mount: `gitlite log -d ~/mnt/repo`, `gitlite commit ~/mnt/repo -m "edit"`.

Set a default with `gitlite config set --repo owner/name [--branch main] [--token T]`.

## Limits

- GitHub.com only; GitHub Enterprise is not supported.
- GitHub tree API truncates very large repos; blob limit is 100 MB.
- No automatic merge; use `gitlite resolve PATH --mine|--theirs`.
- Empty directories and submodules are not represented; large-file throughput is
  prototype-level.
