# gitlite

**一个 SVN 风格的 GitHub 客户端，带按需读取的 FUSE 工作副本。**

[English](README.md)

`gitlite` 没有 `clone`、`push`、`pull`，本地也没有 `.git` 目录。提交通过
GitHub Git Data API 直接创建在 GitHub 上，`log` 直接读取 GitHub 历史。工作副本
是一个 FUSE 挂载点，只有真正读取某个文件时才下载它的内容。

> 状态：实验性原型。目前只支持 Linux FUSE，在 OrbStack Ubuntu arm64 VM 上开发
> 和测试。与 GitHub 官方无关。

## 为什么

普通 Git checkout 会把所有文件物化到本地，并保留一个本地对象库。仓库很大时，这
会带来磁盘占用、checkout 时间和 `status`/`log` 对本地 clone 的依赖。

`gitlite` 把服务器作为唯一事实来源：

- 工作副本是某个 GitHub commit 的虚拟视图；
- blob 按需下载，按 SHA-1 内容寻址缓存；
- 修改、删除、冲突保存在 SQLite；
- `commit` 在 GitHub 上创建 blob/tree/commit 并更新分支 ref；
- `log`、`list`、`cat` 直接查询 GitHub。

## 架构

```
                         GitHub (api.github.com)
                        ▲                         │
     create blob/tree/commit/ref                 │ tree + blob（按需）
                        │                         ▼
 CLI ── Unix socket ── Daemon ── FUSE ── 合并工作副本
                        │          ├─ upper:  state.db (SQLite)
                        │          └─ lower:  GitHub 快照 + blobs/ 缓存
                        └─ log / list / cat 直接访问 GitHub
```

- **lower 层**：GitHub commit 的 tree 元数据，以及内容寻址的 blob 缓存
  （`blobs/<sha[:2]>/<sha>`）。文件第一次被读取时才下载；没访问过的文件不会落盘。
- **upper 层**：SQLite 保存 `upper_files`（内容、mode、SHA）、`upper_dirs`、
  `removed` tombstone，以及 `conflicts`（base/local/remote 三方版本）。第一次写
  lower 文件会触发 copy-up。
- **提交路径**：`POST /git/blobs` → `POST /git/trees`（带 `base_tree`）→
  `POST /git/commits` → `PATCH /git/refs/heads/<branch>`。ref 更新是
  fast-forward 检查；落后时提交会被拒绝。
- **page cache**：切换 base 后，对变更路径发
  `FUSE_NOTIFY_INVAL_INODE(len=-1)` 和 `NOTIFY_INVAL_ENTRY`，已打开的 fd 和
  dentry 也能读到新内容。
- **不使用 git 命令行**：gitlite 自己计算 Git blob ID，其余全部走 REST。外部命令
  只有 daemon 自重启和 `fusermount3 -u`。

## 环境要求

- Linux + FUSE 3（`/dev/fuse`、`fusermount3`）
- Go 1.26+ 构建
- 私有仓库和提交需要 GitHub token

公共仓库可以不带 token 只读挂载，受 GitHub 匿名 API 限流约束。

## 构建

```bash
git clone https://github.com/maruyue/gitlite.git
cd gitlite
./build.sh
```

`build.sh` 使用 `CGO_ENABLED=0`、trimpath 和 strip symbols 生成静态二进制。旧的单行
命令仍然可用：

```bash
go build -o gitlite .
```

## 快速开始

```bash
export GITLITE_TOKEN=ghp_xxx        # 公共仓库只读可省略
mkdir -p ~/mnt/repo
./gitlite mount --repo owner/name --dir ~/mnt/repo --branch main

ls ~/mnt/repo
cat ~/mnt/repo/README.md
```

在工作副本内，repo 和 API 上下文会从当前挂载自动推断：

```bash
cd ~/mnt/repo
gitlite status
gitlite diff
gitlite log -v
```

修改并直接提交到 GitHub：

```bash
echo "change" >> README.md
gitlite status
gitlite diff
gitlite commit -m "edit README"
gitlite update          # 前进到 GitHub HEAD
gitlite unmount ~/mnt/repo
```

在任意目录，可以显式传工作副本路径或使用配置：

```bash
gitlite commit ~/mnt/repo -m "edit"
gitlite status ~/mnt/repo
gitlite log -d ~/mnt/repo -v
```

## 配置

```bash
gitlite config set --repo owner/name [--branch main] [--token T]
gitlite config show
gitlite config path
```

配置保存在 `~/.config/gitlite/config.json`，权限 `0600`。也可以用
`GITLITE_TOKEN` 或 `GITHUB_TOKEN` 环境变量。

优先级：命令行参数 → 显式指定/当前工作副本 → 配置文件 → GitHub 默认值。

## 命令

| 命令 | 作用 |
| --- | --- |
| `gitlite mount --repo o/r --dir MNT [--branch main] [--token T]` | 挂载 FUSE 工作副本 |
| `gitlite unmount [MNT]` | 停止 daemon 并卸载 |
| `gitlite status [MNT]` | 显示 A/M/D/C 状态 |
| `gitlite diff [MNT\|PATH...]` | 本地修改 vs GitHub 快照 |
| `gitlite commit -m MSG [MNT\|PATH...]` | 提交指定路径（默认全部） |
| `gitlite update [MNT] [--force]` | 前进到 GitHub HEAD；重叠修改生成冲突 |
| `gitlite conflicts [MNT\|PATH]` | 列出冲突或显示三方内容 |
| `gitlite resolve PATH (--mine\|--theirs)` | 保留本地或采用 GitHub 版本 |
| `gitlite revert [MNT\|PATH...]` | 丢弃本地修改（无参数 = 全部） |
| `gitlite info [MNT]` | 快照、缓存和本地统计 |
| `gitlite log [-n N] [-v]` | GitHub 提交历史 |
| `gitlite list [PATH] [-R] [--rev SHA\|HEAD]` | GitHub tree 列表 |
| `gitlite cat PATH[@REV]` | 读取 GitHub 上某个版本的文件 |

## 提交与冲突语义

`commit`：

1. 只上传新增/修改的 blob；目录删除会展开成文件级删除。
2. 用当前快照 tree 作为 `base_tree` 创建新 tree。
3. 创建 commit，parent 为当前快照 commit。
4. 更新分支 ref；GitHub 对非 fast-forward 返回 422。
5. 重新拉取新 tree、切换快照，只清理“内容仍与提交时一致”的 upper 行。

`update`：

- 无重叠：快照前进，本地修改保留。
- 同一路径两边都改（`modify/modify`、`add/add`、`delete/modify`）：在 SQLite
  中写入 base/local/remote 三份内容；commit 被阻止，直到
  `resolve --mine` 或 `resolve --theirs`。
- `--force`：保留本地版本，不生成冲突记录。

## 数据布局

```
~/.local/state/gitlite/mounts/<mountpoint-hash>/
  state.db        SQLite：upper_files / upper_dirs / removed /
                  conflicts / base_entries / meta
  blobs/xx/<sha>  按需下载的 GitHub blob 缓存
  runtime.json    pid / mountpoint / socket
  ctl.sock        CLI <-> daemon
  daemon.log
```

## 限制

- GitHub 递归 tree API 对超大仓库会 `truncated`；当前直接报错，不做分页遍历。
- GitHub blob 上限 100MB。
- Git 不能表示空目录；submodule 显示为空目录。
- 不做文本自动合并；冲突必须显式 resolve。
- 文件模式归一到 `100644`、`100755`、`120000`。
- tree/commit 创建与 ref 更新不是单个原子 GitHub 操作；ref 更新失败可能留下不可达
  对象（无害）。
- 当前 upper 层按整块 BLOB 读写，大文件吞吐一般；下一步是分块 content store。
- FUSE 仅支持 Linux；不支持 GitHub Enterprise，API 固定为
  `https://api.github.com`。

## 已验证

- 真实公共 GitHub 仓库的只读挂载、`log`、`list`、`cat`。
- 本地修改、`status`、`diff`、`revert`、copy-up。
- 语法检查：`go test ./...`、`go vet ./...`、`staticcheck ./...`、
  `deadcode ./...`。
- 写路径和冲突逻辑在项目收敛为 GitHub-only 之前做过回归；真实 GitHub 写需要
  token，本仓库没有对公共仓库执行写测试。

## 源码结构

```
build.sh                构建脚本
main.go                 CLI
internal/gitobj         Git blob SHA 和文件模式
internal/remote         GitHub REST 客户端
internal/state          SQLite 工作区：快照、upper、tombstone、冲突、提交/更新
internal/fusefs         FUSE 合并视图（lower + SQLite upper）
internal/daemon         daemon、Unix socket 控制、挂载生命周期
scripts/demo.sh         公共仓库只读演示
```
