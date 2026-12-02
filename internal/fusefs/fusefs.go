// Package fusefs exposes a gitlite working copy as a FUSE file system. The
// merged view is implemented here: reads fall through to the remote snapshot
// via the state layer, and writes are copied into SQLite (copy-up), exactly
// like an overlay file system but without kernel overlayfs.
package fusefs

import (
	"context"
	"errors"
	"hash/fnv"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"gitlite/internal/state"
)

type FS struct {
	Store  *state.Store
	server *fuse.Server
	root   *Node
	uid    uint32
	gid    uint32
}

type Node struct {
	fs.Inode
	fsys *FS
	path string
}

var (
	_ fs.NodeLookuper   = (*Node)(nil)
	_ fs.NodeGetattrer  = (*Node)(nil)
	_ fs.NodeReaddirer  = (*Node)(nil)
	_ fs.NodeOpener     = (*Node)(nil)
	_ fs.NodeCreater    = (*Node)(nil)
	_ fs.NodeMkdirer    = (*Node)(nil)
	_ fs.NodeUnlinker   = (*Node)(nil)
	_ fs.NodeRmdirer    = (*Node)(nil)
	_ fs.NodeRenamer    = (*Node)(nil)
	_ fs.NodeSetattrer  = (*Node)(nil)
	_ fs.NodeSymlinker  = (*Node)(nil)
	_ fs.NodeReadlinker = (*Node)(nil)
	_ fs.NodeStatfser   = (*Node)(nil)
	_ fs.NodeAccesser   = (*Node)(nil)
)

func Mount(mountpoint string, store *state.Store) (*FS, error) {
	f := &FS{
		Store: store,
		uid:   uint32(os.Getuid()),
		gid:   uint32(os.Getgid()),
	}
	root := &Node{fsys: f, path: ""}
	f.root = root
	entry := time.Second
	attr := time.Second
	neg := 500 * time.Millisecond
	opts := &fs.Options{
		MountOptions: fuse.MountOptions{
			FsName:        "gitlite",
			Name:          "gitlite",
			DisableXAttrs: true,
			MaxWrite:      1 << 20,
			Options:       []string{"default_permissions"},
		},
		EntryTimeout:    &entry,
		AttrTimeout:     &attr,
		NegativeTimeout: &neg,
		UID:             f.uid,
		GID:             f.gid,
	}
	server, err := fs.Mount(mountpoint, root, opts)
	if err != nil {
		return nil, err
	}
	f.server = server
	return f, nil
}

func (f *FS) Wait() { f.server.Wait() }

func (f *FS) Unmount() error { return f.server.Unmount() }

func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, state.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, state.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, state.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, state.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, state.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, state.ErrInvalid):
		return syscall.EINVAL
	default:
		return syscall.EIO
	}
}

func unixMode(info state.NodeInfo) uint32 {
	switch info.Kind {
	case "dir", "submodule":
		return syscall.S_IFDIR | 0755
	case "symlink":
		return syscall.S_IFLNK | 0777
	default:
		perm := uint32(0644)
		if info.Mode&0111 != 0 {
			perm = 0755
		}
		return syscall.S_IFREG | perm
	}
}

func inoForPath(p string) uint64 {
	if p == "" {
		return 1
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	v := h.Sum64()
	if v < 2 {
		v += 2
	}
	return v
}

func fillAttr(f *FS, info state.NodeInfo, a *fuse.Attr) {
	ino := inoForPath(info.Path)
	a.Ino = ino
	a.Size = uint64(info.Size)
	a.Blocks = (a.Size + 511) / 512
	a.Blksize = 4096
	a.Mode = unixMode(info)
	a.Nlink = 1
	if info.IsDir() {
		a.Nlink = 2
	}
	a.Uid = f.uid
	a.Gid = f.gid
	ts := info.MTime
	if ts.IsZero() {
		ts = time.Now()
	}
	a.Atime = uint64(ts.Unix())
	a.Mtime = uint64(ts.Unix())
	a.Ctime = uint64(ts.Unix())
	a.Atimensec = uint32(ts.Nanosecond())
	a.Mtimensec = uint32(ts.Nanosecond())
	a.Ctimensec = uint32(ts.Nanosecond())
}

// p returns the current path of this node. It is derived from the inode tree
// so renames (which reparent inodes) do not leave stale path strings behind.
func (n *Node) p() string {
	if n.fsys == nil || n.fsys.root == nil {
		return n.path
	}
	root := n.fsys.root.EmbeddedInode()
	in := n.EmbeddedInode()
	if in == root {
		return ""
	}
	p := in.Path(root)
	if p == "" {
		return n.path
	}
	return p
}

func (n *Node) newChild(ctx context.Context, info state.NodeInfo, out *fuse.EntryOut) *fs.Inode {
	fillAttr(n.fsys, info, &out.Attr)
	child := &Node{fsys: n.fsys, path: info.Path}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: unixMode(info), Ino: inoForPath(info.Path)})
}

func (n *Node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return nil, syscall.EINVAL
	}
	child := join(n.p(), name)
	info, ok, err := n.fsys.Store.Resolve(child)
	if err != nil {
		return nil, errno(err)
	}
	if !ok {
		out.SetEntryTimeout(200 * time.Millisecond)
		return nil, syscall.ENOENT
	}
	return n.newChild(ctx, info, out), 0
}

func (n *Node) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, ok, err := n.fsys.Store.Resolve(n.p())
	if err != nil {
		return errno(err)
	}
	if !ok {
		return syscall.ENOENT
	}
	fillAttr(n.fsys, info, &out.Attr)
	return 0
}

func (n *Node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	infos, err := n.fsys.Store.ReadDir(ctx, n.p())
	if err != nil {
		return nil, errno(err)
	}
	entries := make([]fuse.DirEntry, 0, len(infos))
	for _, info := range infos {
		_, name := splitPath(info.Path)
		entries = append(entries, fuse.DirEntry{
			Name: name,
			Mode: unixMode(info),
			Ino:  inoForPath(info.Path),
		})
	}
	return fs.NewListDirStream(entries), 0
}

func (n *Node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	info, ok, err := n.fsys.Store.Resolve(n.p())
	if err != nil {
		return nil, 0, errno(err)
	}
	if !ok {
		return nil, 0, syscall.ENOENT
	}
	if info.IsDir() {
		return nil, 0, syscall.EISDIR
	}
	if info.Kind == "symlink" && flags&syscall.O_NOFOLLOW != 0 {
		return nil, 0, syscall.ELOOP
	}
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC) != 0 {
		if err := n.fsys.Store.EnsureUpper(ctx, n.p()); err != nil {
			return nil, 0, errno(err)
		}
		if flags&syscall.O_TRUNC != 0 {
			if err := n.fsys.Store.Truncate(ctx, n.p(), 0); err != nil {
				return nil, 0, errno(err)
			}
		}
	}
	return &fileHandle{fsys: n.fsys, node: n, path: n.p(), flags: flags}, 0, 0
}

func (n *Node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	child := join(n.p(), name)
	if flags&syscall.O_EXCL != 0 {
		if _, ok, err := n.fsys.Store.Resolve(child); err != nil {
			return nil, nil, 0, errno(err)
		} else if ok {
			return nil, nil, 0, syscall.EEXIST
		}
	}
	info, err := n.fsys.Store.CreateFile(ctx, child, mode)
	if err != nil {
		return nil, nil, 0, errno(err)
	}
	inode := n.newChild(ctx, info, out)
	var childNode *Node
	if ops := inode.Operations(); ops != nil {
		childNode, _ = ops.(*Node)
	}
	return inode, &fileHandle{fsys: n.fsys, node: childNode, path: child, flags: flags}, 0, 0
}

func (n *Node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	child := join(n.p(), name)
	info, err := n.fsys.Store.Mkdir(child)
	if err != nil {
		return nil, errno(err)
	}
	return n.newChild(ctx, info, out), 0
}

func (n *Node) Unlink(ctx context.Context, name string) syscall.Errno {
	return errno(n.fsys.Store.Unlink(join(n.p(), name)))
}

func (n *Node) Rmdir(ctx context.Context, name string) syscall.Errno {
	return errno(n.fsys.Store.Rmdir(join(n.p(), name)))
}

func (n *Node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	parent, ok := newParent.(*Node)
	if !ok {
		return syscall.EXDEV
	}
	const renameNoReplace = 1
	if flags != 0 && flags != renameNoReplace {
		return syscall.EINVAL
	}
	oldPath := join(n.p(), name)
	newPath := join(parent.p(), newName)
	if flags == renameNoReplace {
		if _, exists, err := n.fsys.Store.Resolve(newPath); err != nil {
			return errno(err)
		} else if exists {
			return syscall.EEXIST
		}
	}
	return errno(n.fsys.Store.Rename(ctx, oldPath, newPath))
}

func (n *Node) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	return n.fsys.applySetattr(ctx, n.p(), in, out)
}

func (n *Node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	child := join(n.p(), name)
	info, err := n.fsys.Store.Symlink(child, target)
	if err != nil {
		return nil, errno(err)
	}
	return n.newChild(ctx, info, out), 0
}

func (n *Node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	data, _, err := n.fsys.Store.ReadFile(ctx, n.p())
	if err != nil {
		return nil, errno(err)
	}
	return data, 0
}

func (n *Node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	var st syscall.Statfs_t
	if err := syscall.Statfs(n.fsys.Store.Dir(), &st); err != nil {
		return errno(err)
	}
	out.FromStatfsT(&st)
	if snap := n.fsys.Store.Snapshot(); snap != nil {
		var files uint64
		for _, e := range snap.Entries {
			if !e.IsDir() {
				files++
			}
		}
		out.Files = files + 1024
		out.Ffree = 1024
	}
	return 0
}

func (n *Node) Access(ctx context.Context, mask uint32) syscall.Errno {
	return 0
}

func (f *FS) applySetattr(ctx context.Context, path string, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if size, ok := in.GetSize(); ok {
		if err := f.Store.Truncate(ctx, path, int64(size)); err != nil {
			return errno(err)
		}
	}
	if mode, ok := in.GetMode(); ok {
		if err := f.Store.Chmod(path, mode); err != nil {
			return errno(err)
		}
	}
	if mt, ok := in.GetMTime(); ok {
		if err := f.Store.Utimes(path, mt); err != nil {
			return errno(err)
		}
	}
	info, exists, err := f.Store.Resolve(path)
	if err != nil {
		return errno(err)
	}
	if !exists {
		return syscall.ENOENT
	}
	fillAttr(f, info, &out.Attr)
	return 0
}

func join(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func splitPath(p string) (parent, name string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	return p[:i], p[i+1:]
}

type fileHandle struct {
	fsys  *FS
	node  *Node
	path  string
	flags uint32
}

func (h *fileHandle) p() string {
	if h.node != nil {
		if p := h.node.p(); p != "" {
			return p
		}
	}
	return h.path
}

var (
	_ fs.FileReader    = (*fileHandle)(nil)
	_ fs.FileWriter    = (*fileHandle)(nil)
	_ fs.FileFlusher   = (*fileHandle)(nil)
	_ fs.FileReleaser  = (*fileHandle)(nil)
	_ fs.FileFsyncer   = (*fileHandle)(nil)
	_ fs.FileGetattrer = (*fileHandle)(nil)
	_ fs.FileSetattrer = (*fileHandle)(nil)
)

func (h *fileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	data, _, err := h.fsys.Store.ReadFile(ctx, h.p())
	if err != nil {
		return nil, errno(err)
	}
	if off >= int64(len(data)) {
		return fuse.ReadResultData(nil), 0
	}
	end := off + int64(len(dest))
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return fuse.ReadResultData(data[off:end]), 0
}

func (h *fileHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	n, err := h.fsys.Store.WriteAt(ctx, h.p(), off, data)
	if err != nil {
		return 0, errno(err)
	}
	return uint32(n), 0
}

func (h *fileHandle) Flush(ctx context.Context) syscall.Errno               { return 0 }
func (h *fileHandle) Release(ctx context.Context) syscall.Errno             { return 0 }
func (h *fileHandle) Fsync(ctx context.Context, flags uint32) syscall.Errno { return 0 }

func (h *fileHandle) Getattr(ctx context.Context, out *fuse.AttrOut) syscall.Errno {
	info, ok, err := h.fsys.Store.Resolve(h.p())
	if err != nil {
		return errno(err)
	}
	if !ok {
		return syscall.ENOENT
	}
	fillAttr(h.fsys, info, &out.Attr)
	return 0
}

func (h *fileHandle) Setattr(ctx context.Context, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	return h.fsys.applySetattr(ctx, h.p(), in, out)
}

// InvalidatePaths asks the kernel to drop cached data and dentries for paths
// that changed outside the FUSE call path (update/commit/revert/resolve).
// FUSE's NOTIFY_INVAL_INODE uses length -1 to mean "the whole file"; a zero
// length would invalidate an empty range and leave stale page cache behind.
func (f *FS) InvalidatePaths(paths []string) {
	if len(paths) == 0 || f.root == nil {
		return
	}
	var walk func(inode *fs.Inode)
	walk = func(inode *fs.Inode) {
		if inode == nil {
			return
		}
		if node, ok := inode.Operations().(*Node); ok {
			for _, p := range paths {
				np := node.p()
				if p == "" || np == p || strings.HasPrefix(np, p+"/") {
					_ = inode.NotifyContent(0, -1)
					break
				}
			}
		}
		for _, ch := range inode.Children() {
			walk(ch)
		}
	}
	walk(f.root.EmbeddedInode())

	// Drop cached dentries (including negative lookups) along every changed
	// path, otherwise a newly added or deleted entry can stay invisible for
	// the entry timeout even though the data cache was invalidated.
	root := f.root.EmbeddedInode()
	for _, p := range paths {
		if p == "" {
			for name := range root.Children() {
				_ = root.NotifyEntry(name)
			}
			continue
		}
		inode := root
		for _, name := range strings.Split(strings.Trim(p, "/"), "/") {
			if inode == nil {
				break
			}
			_ = inode.NotifyEntry(name)
			inode = inode.GetChild(name)
		}
	}
}
