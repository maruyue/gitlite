# gitlite

**一个 SVN 风格的 GitHub 客户端，带按需读取的 FUSE 工作副本。**

[English](README.md)

没有 `clone` / `push` / `pull`，本地也没有 `.git`。提交通过 GitHub Git Data API
直接创建在 GitHub 上。工作副本是 FUSE 挂载点，文件内容只在读取时下载。

## 原理

- **lower** — GitHub commit 的 tree + 内容寻址的 blob 缓存；没读过的文件不落盘。
- **upper** — SQLite 保存修改、删除和冲突三方内容；第一次写触发 copy-up。
- **commit** — `blobs → tree (base_tree) → commit → ref`；GitHub 拒绝落后
  （非 fast-forward）的更新。
- **history** — `log` / `list` / `cat` 直接查询 GitHub。
- **无 git 命令行** — 纯 FUSE + GitHub REST；外部命令只有 daemon 自重启和
  `fusermount3`。

## 要求

- Linux + FUSE 3（`/dev/fuse`、`fusermount3`）
- Go 1.26+ 构建
- 私有仓库和提交需要 GitHub token；公共仓库只读不需要

## 构建

```bash
git clone https://github.com/maruyue/gitlite.git
cd gitlite
./build.sh
```

## 使用

```bash
export GITLITE_TOKEN=ghp_xxx        # 公共仓库只读可省略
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

在工作副本内，`--repo` 和 `-d` 会自动推断。在其他目录可传挂载点：
`gitlite log -d ~/mnt/repo`、`gitlite commit ~/mnt/repo -m "edit"`。

可用 `gitlite config set --repo owner/name [--branch main] [--token T]` 设置默认仓库。

## 限制

- 只支持 GitHub.com，不支持 GitHub Enterprise。
- GitHub tree API 对超大仓库会截断；blob 上限 100MB。
- 不自动合并；冲突用 `gitlite resolve PATH --mine|--theirs`。
- 空目录和 submodule 无法表示；大文件吞吐目前是原型水平。
