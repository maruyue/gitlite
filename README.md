# gitlite

**An SVN-style GitHub client with a lazy FUSE working copy.**

[简体中文](README.zh-CN.md)

`gitlite` has no `clone`, `push`, or `pull`. There is no local `.git` directory.
Commits are created directly on GitHub through the Git Data API, and `log` reads
history from GitHub. The working copy is a FUSE mount that only downloads file
content when it is actually read.

> Status: experimental prototype. Linux FUSE only; developed and tested on an
> OrbStack Ubuntu arm64 VM. Not affiliated with GitHub.

## Why

A normal Git checkout materializes every file and keeps a local object database.
For a large repository that is slow, consumes disk, and makes `status`/`log`
depend on a local clone.

`gitlite` keeps the server as the source of truth:

- the working copy is a virtual view of a GitHub commit;
- blobs are fetched on demand and cached by SHA-1;
- edits, deletions, and conflicts live in SQLite;
- `commit` creates blobs, a tree, a commit, and updates the branch ref on GitHub;
- `log`, `list`, and `cat` query GitHub directly.

## Architecture

```
                         GitHub (api.github.com)
                        ▲                         │
     create blob/tree/commit/ref                 │ tree + blob (on demand)
                        │                         ▼
 CLI ── Unix socket ── Daemon ── FUSE ── merged working copy
                        │          ├─ upper:  state.db (SQLite)
                        │          └─ lower:  GitHub snapshot + blobs/ cache
                        └─ log / list / cat talk to GitHub directly
```

- **Lower layer**: the tree metadata of a GitHub commit, plus a content-addressed
  blob cache (`blobs/<sha[:2]>/<sha>`). A file is downloaded the first time it is
  read; untouched files never reach local disk.
- **Upper layer**: SQLite stores `upper_files` (content, mode, SHA),
  `upper_dirs`, `removed` tombstones, and `conflicts` (base/local/remote
  versions). The first write to a lower file triggers copy-up.
- **Commit path**: `POST /git/blobs` → `POST /git/trees` with `base_tree` →
  `POST /git/commits` → `PATCH /git/refs/heads/<branch>`. The ref update is a
  fast-forward check; an out-of-date commit is rejected.
- **Page cache**: after a base switch, changed paths get
  `FUSE_NOTIFY_INVAL_INODE(len=-1)` plus `NOTIFY_INVAL_ENTRY`, so open file
  descriptors and dentries see the new content.
- **No git CLI**: gitlite computes Git blob IDs itself and talks REST for
  everything else. The only external commands are daemon re-exec and
  `fusermount3 -u`.

## Requirements

- Linux with FUSE 3 (`/dev/fuse`, `fusermount3`)
- Go 1.26+ to build
- A GitHub token for private repositories and for commits

Public repositories can be mounted read-only without a token, subject to
GitHub's anonymous API rate limit.

## Build

```bash
git clone https://github.com/maruyue/gitlite.git
cd gitlite
./build.sh
```

`build.sh` builds a static binary with `CGO_ENABLED=0`, trimpath, and stripped
symbols. The older one-liner still works:

```bash
go build -o gitlite .
```

## Quick start

```bash
export GITLITE_TOKEN=ghp_xxx        # optional for public read-only
mkdir -p ~/mnt/repo
./gitlite mount --repo owner/name --dir ~/mnt/repo --branch main

ls ~/mnt/repo
cat ~/mnt/repo/README.md
```

Inside the mount, repository and API context is inferred from the working copy:

```bash
cd ~/mnt/repo
gitlite status
gitlite diff
gitlite log -v
```

Edit and commit directly to GitHub:

```bash
echo "change" >> README.md
gitlite status
gitlite diff
gitlite commit -m "edit README"
gitlite update          # advance to GitHub HEAD
gitlite unmount ~/mnt/repo
```

From any directory, pass a mount path or use the config:

```bash
gitlite commit ~/mnt/repo -m "edit"
gitlite status ~/mnt/repo
gitlite log -d ~/mnt/repo -v
```

## Configuration

```bash
gitlite config set --repo owner/name [--branch main] [--token T]
gitlite config show
gitlite config path
```

Config is stored at `~/.config/gitlite/config.json` with mode `0600`.
`GITLITE_TOKEN` or `GITHUB_TOKEN` can be used instead of the config token.

Precedence: command-line flags → explicit working copy (`-d`/path) or current
mount → config file → GitHub defaults.

## Commands

| Command | Purpose |
| --- | --- |
| `gitlite mount --repo o/r --dir MNT [--branch main] [--token T]` | Mount a FUSE working copy |
| `gitlite unmount [MNT]` | Stop the daemon and unmount |
| `gitlite status [MNT]` | Show A/M/D/C status |
| `gitlite diff [MNT\|PATH...]` | Local changes vs the GitHub snapshot |
| `gitlite commit -m MSG [MNT\|PATH...]` | Commit selected paths (default: all) |
| `gitlite update [MNT] [--force]` | Advance to GitHub HEAD; overlapping edits conflict |
| `gitlite conflicts [MNT\|PATH]` | List conflicts or show three-way content |
| `gitlite resolve PATH (--mine\|--theirs)` | Keep local or take GitHub version |
| `gitlite revert [MNT\|PATH...]` | Discard local changes (no args: all) |
| `gitlite info [MNT]` | Snapshot, cache, and local status |
| `gitlite log [-n N] [-v]` | GitHub commit history |
| `gitlite list [PATH] [-R] [--rev SHA\|HEAD]` | GitHub tree listing |
| `gitlite cat PATH[@REV]` | Read a file from GitHub |

## Commit and conflict semantics

`commit`:

1. Upload only added/modified blobs. Directory deletions are expanded to
   file-level deletions.
2. Create a tree with `base_tree` set to the current snapshot tree.
3. Create a commit whose parent is the current snapshot commit.
4. Update the branch ref. GitHub rejects non-fast-forward updates with 422.
5. Re-fetch the new tree, switch the snapshot, and remove only the upper-layer
   entries whose content still matches what was committed.

`update`:

- No overlap: the snapshot advances and local changes remain.
- Both sides changed the same path (`modify/modify`, `add/add`,
  `delete/modify`): a conflict row stores base, local, and remote content in
  SQLite. Commit is blocked until `resolve --mine` or `resolve --theirs`.
- `--force`: keep local changes without creating conflict rows.

## Storage layout

```
~/.local/state/gitlite/mounts/<mountpoint-hash>/
  state.db        SQLite: upper_files / upper_dirs / removed /
                  conflicts / base_entries / meta
  blobs/xx/<sha>  on-demand GitHub blob cache
  runtime.json    pid / mountpoint / socket
  ctl.sock        CLI <-> daemon
  daemon.log
```

## Limitations

- GitHub's recursive tree API is truncated for very large repositories; gitlite
  currently reports an error instead of walking trees page by page.
- GitHub blob size limit is 100 MB.
- Git cannot represent empty directories; submodules appear as empty
  directories.
- No automatic text merge. Conflicts require explicit resolution.
- File modes are normalized to `100644`, `100755`, or `120000`.
- Creating a tree/commit and updating the ref is not one atomic GitHub
  operation; a failed ref update can leave unreachable objects (harmless).
- The current upper layer reads/writes whole BLOB values, so very large files
  have modest throughput. A chunked content store is the next performance step.
- FUSE is Linux-only. GitHub Enterprise is not supported; the API base is fixed
  to `https://api.github.com`.

## Verified

- Read-only mount, `log`, `list`, and `cat` against public GitHub repositories.
- Local edit, `status`, `diff`, `revert`, and copy-up behavior.
- Syntax checks: `go test ./...`, `go vet ./...`, `staticcheck ./...`,
  `deadcode ./...`.
- Write and conflict paths were exercised before the project was narrowed to
  GitHub-only; real GitHub writes require a token and were not run against a
  public repository in this checkout.

## Project layout

```
build.sh                build script
main.go                 CLI
internal/gitobj         Git blob SHA and file modes
internal/remote         GitHub REST client
internal/state          SQLite working copy: snapshot, upper, tombstones,
                        conflicts, commit/update
internal/fusefs         FUSE merged view (lower + SQLite upper)
internal/daemon         daemon, Unix socket control, mount lifecycle
scripts/demo.sh         read-only public-repo demo
```
