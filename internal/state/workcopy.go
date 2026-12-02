package state

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"gitlite/internal/gitobj"
)

var (
	ErrNotExist = errors.New("no such file or directory")
	ErrExist    = errors.New("file exists")
	ErrIsDir    = errors.New("is a directory")
	ErrNotDir   = errors.New("not a directory")
	ErrNotEmpty = errors.New("directory not empty")
	ErrInvalid  = errors.New("invalid argument")
	ErrConflict = errors.New("unresolved conflicts")
	ErrNothing  = errors.New("nothing to commit")
)

type NodeInfo struct {
	Path  string
	Kind  string // file, dir, symlink, submodule
	Mode  uint32 // git mode
	SHA   string
	Size  int64
	MTime time.Time
}

func (n NodeInfo) IsDir() bool { return n.Kind == "dir" || n.Kind == "submodule" }

type upperMeta struct {
	Path  string
	Mode  uint32
	SHA   string
	Size  int64
	MTime time.Time
}

func (s *Store) upperMeta(path string) (*upperMeta, error) {
	var m upperMeta
	var ns int64
	err := s.db.QueryRow(`SELECT path,mode,sha,length(content),mtime_ns FROM upper_files WHERE path=?`, path).
		Scan(&m.Path, &m.Mode, &m.SHA, &m.Size, &ns)
	if err != nil {
		return nil, err
	}
	m.MTime = time.Unix(0, ns)
	return &m, nil
}

func (s *Store) upperContent(path string) ([]byte, bool, error) {
	var data []byte
	err := s.db.QueryRow(`SELECT content FROM upper_files WHERE path=?`, path).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *Store) upperDir(path string) (time.Time, bool, error) {
	var ns int64
	err := s.db.QueryRow(`SELECT mtime_ns FROM upper_dirs WHERE path=?`, path).Scan(&ns)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(0, ns), true, nil
}

func (s *Store) removedKind(path string) (string, bool, error) {
	var kind string
	err := s.db.QueryRow(`SELECT kind FROM removed WHERE path=?`, path).Scan(&kind)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return kind, true, nil
}

func (s *Store) hiddenByRemoved(path string) (bool, error) {
	for p := path; ; {
		_, ok, err := s.removedKind(p)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
		if p == "" {
			return false, nil
		}
		p, _ = splitPath(p)
	}
}

func (s *Store) hasUpperChildren(path string) (bool, error) {
	pattern := "%"
	if path != "" {
		pattern = escapeLike(path+"/") + "%"
	}
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM upper_files WHERE path LIKE ? ESCAPE '\'
		UNION ALL SELECT 1 FROM upper_dirs WHERE path LIKE ? ESCAPE '\' LIMIT 1`, pattern, pattern).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// upperPathsUnder returns paths stored in the SQLite upper layer below dir.
func (s *Store) upperPathsUnder(dir string) ([]string, error) {
	pattern := "%"
	if dir != "" {
		pattern = escapeLike(dir+"/") + "%"
	}
	seen := map[string]bool{}
	var out []string
	for _, table := range []string{"upper_files", "upper_dirs"} {
		rows, err := s.db.Query(`SELECT path FROM `+table+` WHERE path LIKE ? ESCAPE '\'`, pattern)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		rows.Close()
	}
	return out, nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// Resolve returns the effective state of a path: upper layer first, then the
// server snapshot, with tombstones hiding removed lower paths.
func (s *Store) Resolve(path string) (NodeInfo, bool, error) {
	if path == "" {
		snap := s.Snapshot()
		t := time.Now()
		if snap != nil && !snap.Time.IsZero() {
			t = snap.Time
		}
		return NodeInfo{Path: "", Kind: "dir", Mode: gitobj.ModeDir, MTime: t}, true, nil
	}
	if m, err := s.upperMeta(path); err == nil {
		kind := "file"
		if m.Mode&0170000 == gitobj.ModeSymlink&0170000 {
			kind = "symlink"
		}
		return NodeInfo{Path: path, Kind: kind, Mode: m.Mode, SHA: m.SHA, Size: m.Size, MTime: m.MTime}, true, nil
	} else if err != sql.ErrNoRows {
		return NodeInfo{}, false, err
	}
	if mt, ok, err := s.upperDir(path); err != nil {
		return NodeInfo{}, false, err
	} else if ok {
		return NodeInfo{Path: path, Kind: "dir", Mode: gitobj.ModeDir, MTime: mt}, true, nil
	}
	if kids, err := s.hasUpperChildren(path); err != nil {
		return NodeInfo{}, false, err
	} else if kids {
		return NodeInfo{Path: path, Kind: "dir", Mode: gitobj.ModeDir, MTime: time.Now()}, true, nil
	}
	hidden, err := s.hiddenByRemoved(path)
	if err != nil {
		return NodeInfo{}, false, err
	}
	if hidden {
		return NodeInfo{}, false, nil
	}
	snap := s.Snapshot()
	if snap == nil {
		return NodeInfo{}, false, nil
	}
	e, ok := snap.Entries[path]
	if !ok {
		return NodeInfo{}, false, nil
	}
	kind := "file"
	switch {
	case e.IsDir():
		kind = "dir"
	case e.Kind == "commit" || e.Mode&0170000 == gitobj.ModeSubmodule&0170000:
		kind = "submodule"
	case e.Mode&0170000 == gitobj.ModeSymlink&0170000:
		kind = "symlink"
	}
	return NodeInfo{Path: path, Kind: kind, Mode: e.Mode, SHA: e.SHA, Size: e.Size, MTime: snap.Time}, true, nil
}

func (s *Store) ReadDir(ctx context.Context, path string) ([]NodeInfo, error) {
	info, ok, err := s.Resolve(path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotExist
	}
	if !info.IsDir() {
		return nil, ErrNotDir
	}
	names := map[string]bool{}
	snap := s.Snapshot()
	if snap != nil {
		for _, n := range snap.Children[path] {
			names[n] = true
		}
	}
	upper, err := s.upperPathsUnder(path)
	if err != nil {
		return nil, err
	}
	for _, p := range upper {
		if n, ok := immediateChild(path, p); ok {
			names[n] = true
		}
	}

	out := make([]NodeInfo, 0, len(names))
	for name := range names {
		child := joinPath(path, name)
		ci, ok, err := s.Resolve(child)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, ci)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func immediateChild(dir, p string) (string, bool) {
	if dir == "" {
		if i := strings.IndexByte(p, '/'); i >= 0 {
			return p[:i], true
		}
		return p, true
	}
	prefix := dir + "/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	rest := p[len(prefix):]
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i], true
	}
	return rest, true
}

func (s *Store) readLower(ctx context.Context, path string) ([]byte, uint32, error) {
	snap := s.Snapshot()
	if snap == nil {
		return nil, 0, ErrNotExist
	}
	e, ok := snap.Entries[path]
	if !ok {
		return nil, 0, ErrNotExist
	}
	if e.IsDir() {
		return nil, 0, ErrIsDir
	}
	if e.Kind == "commit" {
		return nil, 0, ErrIsDir
	}
	data, err := s.cache.Get(ctx, e.SHA)
	if err != nil {
		return nil, 0, err
	}
	return data, e.Mode, nil
}

func (s *Store) ReadFile(ctx context.Context, path string) ([]byte, uint32, error) {
	info, ok, err := s.Resolve(path)
	if err != nil {
		return nil, 0, err
	}
	if !ok {
		return nil, 0, ErrNotExist
	}
	if info.IsDir() {
		return nil, 0, ErrIsDir
	}
	if data, ok, err := s.upperContent(path); err != nil {
		return nil, 0, err
	} else if ok {
		return data, info.Mode, nil
	}
	return s.readLower(ctx, path)
}

// copyUp materializes a lower file into the SQLite upper layer.
func (s *Store) copyUp(ctx context.Context, path string) ([]byte, uint32, error) {
	if data, ok, err := s.upperContent(path); err != nil {
		return nil, 0, err
	} else if ok {
		m, err := s.upperMeta(path)
		if err != nil {
			return nil, 0, err
		}
		return data, m.Mode, nil
	}
	hidden, err := s.hiddenByRemoved(path)
	if err != nil {
		return nil, 0, err
	}
	if hidden {
		return nil, 0, ErrNotExist
	}
	data, mode, err := s.readLower(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	if err := s.upsertUpper(path, mode, data, time.Now()); err != nil {
		return nil, 0, err
	}
	return data, mode, nil
}

func (s *Store) EnsureUpper(ctx context.Context, path string) error {
	unlock := s.pathLock(path)
	defer unlock()
	_, _, err := s.copyUp(ctx, path)
	return err
}

func (s *Store) Symlink(path, target string) (NodeInfo, error) {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	if _, ok, err := s.Resolve(path); err != nil {
		return NodeInfo{}, err
	} else if ok {
		return NodeInfo{}, ErrExist
	}
	if err := s.requireParentDir(path); err != nil {
		return NodeInfo{}, err
	}
	if err := s.putUpper(path, gitobj.ModeSymlink, []byte(target)); err != nil {
		return NodeInfo{}, err
	}
	info, _, err := s.Resolve(path)
	return info, err
}

func (s *Store) WriteAt(ctx context.Context, path string, off int64, data []byte) (int, error) {
	if off < 0 {
		return 0, ErrInvalid
	}
	unlock := s.pathLock(path)
	defer unlock()
	content, mode, err := s.copyUp(ctx, path)
	if err != nil {
		return 0, err
	}
	need := int(off) + len(data)
	if need > len(content) {
		grown := make([]byte, need)
		copy(grown, content)
		content = grown
	}
	copy(content[off:], data)
	if err := s.putUpper(path, mode, content); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (s *Store) upsertUpper(path string, mode uint32, content []byte, mtime time.Time) error {
	if content == nil {
		content = []byte{}
	}
	sha := gitobj.BlobHash(content)
	_, err := s.db.Exec(`INSERT INTO upper_files(path,mode,content,sha,mtime_ns) VALUES(?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET mode=excluded.mode,content=excluded.content,sha=excluded.sha,mtime_ns=excluded.mtime_ns`,
		path, mode, content, sha, mtime.UnixNano())
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM removed WHERE path=?`, path)
	return err
}

func (s *Store) putUpper(path string, mode uint32, content []byte) error {
	return s.upsertUpper(path, mode, content, time.Now())
}

func (s *Store) Truncate(ctx context.Context, path string, size int64) error {
	if size < 0 {
		return ErrInvalid
	}
	unlock := s.pathLock(path)
	defer unlock()
	content, mode, err := s.copyUp(ctx, path)
	if err != nil {
		return err
	}
	if int64(len(content)) > size {
		content = content[:size]
	} else if int64(len(content)) < size {
		grown := make([]byte, size)
		copy(grown, content)
		content = grown
	}
	return s.putUpper(path, mode, content)
}

func (s *Store) Chmod(path string, mode uint32) error {
	unlock := s.pathLock(path)
	defer unlock()
	info, ok, err := s.Resolve(path)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotExist
	}
	if info.IsDir() {
		return nil
	}
	if info.Kind == "symlink" {
		return nil
	}
	gitMode := gitobj.ModeFile
	if mode&0111 != 0 {
		gitMode = gitobj.ModeExec
	}
	content, _, err := s.copyUp(context.Background(), path)
	if err != nil {
		return err
	}
	return s.putUpper(path, gitMode, content)
}

func (s *Store) Utimes(path string, mtime time.Time) error {
	unlock := s.pathLock(path)
	defer unlock()
	info, ok, err := s.Resolve(path)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotExist
	}
	if info.IsDir() {
		_, err := s.db.Exec(`INSERT INTO upper_dirs(path,mtime_ns) VALUES(?,?)
			ON CONFLICT(path) DO UPDATE SET mtime_ns=excluded.mtime_ns`, path, mtime.UnixNano())
		return err
	}
	content, mode, err := s.copyUp(context.Background(), path)
	if err != nil {
		return err
	}
	return s.upsertUpper(path, mode, content, mtime)
}

func (s *Store) requireParentDir(path string) error {
	parent, _ := splitPath(path)
	if parent == "" {
		return nil
	}
	pi, ok, err := s.Resolve(parent)
	if err != nil {
		return err
	}
	if !ok || !pi.IsDir() {
		return ErrNotDir
	}
	return nil
}

func (s *Store) CreateFile(ctx context.Context, path string, perm uint32) (NodeInfo, error) {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	if info, ok, err := s.Resolve(path); err != nil {
		return NodeInfo{}, err
	} else if ok {
		if info.IsDir() {
			return NodeInfo{}, ErrIsDir
		}
		if err := s.Truncate(ctx, path, 0); err != nil {
			return NodeInfo{}, err
		}
		info, _, err = s.Resolve(path)
		return info, err
	}
	if err := s.requireParentDir(path); err != nil {
		return NodeInfo{}, err
	}
	mode := gitobj.ModeFile
	if perm&0111 != 0 {
		mode = gitobj.ModeExec
	}
	if err := s.putUpper(path, mode, nil); err != nil {
		return NodeInfo{}, err
	}
	info, _, err := s.Resolve(path)
	return info, err
}

func (s *Store) Mkdir(path string) (NodeInfo, error) {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	if _, ok, err := s.Resolve(path); err != nil {
		return NodeInfo{}, err
	} else if ok {
		return NodeInfo{}, ErrExist
	}
	if err := s.requireParentDir(path); err != nil {
		return NodeInfo{}, err
	}
	now := time.Now()
	if _, err := s.db.Exec(`INSERT INTO upper_dirs(path,mtime_ns) VALUES(?,?)`, path, now.UnixNano()); err != nil {
		return NodeInfo{}, err
	}
	// If a lower file was tombstoned here, the new directory replaces it.
	if kind, ok, err := s.removedKind(path); err == nil && ok && kind != "dir" {
		_, _ = s.db.Exec(`DELETE FROM removed WHERE path=?`, path)
	}
	return NodeInfo{Path: path, Kind: "dir", Mode: gitobj.ModeDir, MTime: now}, nil
}

func (s *Store) Unlink(path string) error {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	info, ok, err := s.Resolve(path)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotExist
	}
	if info.IsDir() {
		return ErrIsDir
	}
	if _, err := s.db.Exec(`DELETE FROM upper_files WHERE path=?`, path); err != nil {
		return err
	}
	snap := s.Snapshot()
	if snap != nil {
		if _, inBase := snap.Entries[path]; inBase {
			_, err = s.db.Exec(`INSERT INTO removed(path,kind) VALUES(?,'file') ON CONFLICT(path) DO UPDATE SET kind='file'`, path)
			return err
		}
	}
	_, err = s.db.Exec(`DELETE FROM removed WHERE path=?`, path)
	return err
}

func (s *Store) Rmdir(path string) error {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	info, ok, err := s.Resolve(path)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotExist
	}
	if !info.IsDir() {
		return ErrNotDir
	}
	children, err := s.ReadDir(context.Background(), path)
	if err != nil {
		return err
	}
	if len(children) > 0 {
		return ErrNotEmpty
	}
	if _, err := s.db.Exec(`DELETE FROM upper_dirs WHERE path=?`, path); err != nil {
		return err
	}
	snap := s.Snapshot()
	if snap != nil {
		if e, inBase := snap.Entries[path]; inBase && e.IsDir() {
			_, err = s.db.Exec(`INSERT INTO removed(path,kind) VALUES(?,'dir') ON CONFLICT(path) DO UPDATE SET kind='dir'`, path)
			return err
		}
	}
	_, err = s.db.Exec(`DELETE FROM removed WHERE path=?`, path)
	return err
}

func (s *Store) Rename(ctx context.Context, oldPath, newPath string) error {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	if oldPath == "" || newPath == "" {
		return ErrInvalid
	}
	if oldPath == newPath {
		return nil
	}
	oldInfo, ok, err := s.Resolve(oldPath)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotExist
	}
	if oldInfo.IsDir() && isUnder(newPath, oldPath) {
		return ErrInvalid
	}
	parent, _ := splitPath(newPath)
	if parent != "" {
		pi, ok, err := s.Resolve(parent)
		if err != nil {
			return err
		}
		if !ok || !pi.IsDir() {
			return ErrNotDir
		}
	}
	newInfo, newOK, err := s.Resolve(newPath)
	if err != nil {
		return err
	}
	if newOK {
		if oldInfo.IsDir() && !newInfo.IsDir() {
			return ErrNotDir
		}
		if !oldInfo.IsDir() && newInfo.IsDir() {
			return ErrIsDir
		}
		if oldInfo.IsDir() && newInfo.IsDir() {
			kids, err := s.ReadDir(ctx, newPath)
			if err != nil {
				return err
			}
			if len(kids) > 0 {
				return ErrNotEmpty
			}
		}
	}
	if oldInfo.IsDir() {
		return s.renameDir(ctx, oldPath, newPath)
	}
	content, mode, err := s.ReadFile(ctx, oldPath)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM upper_files WHERE path=?`, oldPath); err != nil {
		return err
	}
	snap := s.Snapshot()
	if snap != nil {
		if _, inBase := snap.Entries[oldPath]; inBase {
			if _, err := s.db.Exec(`INSERT INTO removed(path,kind) VALUES(?,'file') ON CONFLICT(path) DO UPDATE SET kind='file'`, oldPath); err != nil {
				return err
			}
		} else {
			_, _ = s.db.Exec(`DELETE FROM removed WHERE path=?`, oldPath)
		}
	}
	if err := s.putUpper(newPath, mode, content); err != nil {
		return err
	}
	_, _ = s.db.Exec(`UPDATE conflicts SET path=? WHERE path=?`, newPath, oldPath)
	return nil
}

func (s *Store) renameDir(ctx context.Context, oldPath, newPath string) error {
	sub, err := s.listSubtree(oldPath)
	if err != nil {
		return err
	}
	// Materialize every visible descendant before deleting the source.
	type item struct {
		rel  string
		info NodeInfo
		data []byte
	}
	var files []item
	var dirs []string
	for _, it := range sub {
		rel := relUnder(it.Path, oldPath)
		if rel == "" {
			continue
		}
		if it.IsDir() {
			dirs = append(dirs, rel)
			continue
		}
		data, mode, err := s.ReadFile(ctx, it.Path)
		if err != nil {
			return err
		}
		it.Mode = mode
		files = append(files, item{rel: rel, info: it, data: data})
	}
	for _, d := range dirs {
		rel := joinPath(newPath, d)
		if _, err := s.db.Exec(`INSERT INTO upper_dirs(path,mtime_ns) VALUES(?,?) ON CONFLICT(path) DO UPDATE SET mtime_ns=excluded.mtime_ns`, rel, time.Now().UnixNano()); err != nil {
			return err
		}
		_, _ = s.db.Exec(`DELETE FROM removed WHERE path=?`, rel)
	}
	for _, f := range files {
		if err := s.putUpper(joinPath(newPath, f.rel), f.info.Mode, f.data); err != nil {
			return err
		}
	}
	if err := s.deleteSubtree(oldPath, true); err != nil {
		return err
	}
	_, _ = s.db.Exec(`UPDATE conflicts SET path=? || substr(path, ?) WHERE path LIKE ? ESCAPE '\'`,
		newPath, len(oldPath)+2, escapeLike(oldPath)+"/%")
	return nil
}

// listSubtree returns every effective path at or below dir.
func (s *Store) listSubtree(dir string) ([]NodeInfo, error) {
	candidates := map[string]bool{dir: true}
	snap := s.Snapshot()
	if snap != nil {
		for p := range snap.Entries {
			if isUnder(p, dir) {
				candidates[p] = true
			}
		}
	}
	upper, err := s.upperPathsUnder(dir)
	if err != nil {
		return nil, err
	}
	for _, p := range upper {
		candidates[p] = true
	}
	var out []NodeInfo
	for p := range candidates {
		info, ok, err := s.Resolve(p)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// deleteSubtree removes local state at and below path. If tombstone is true
// and the path exists in the base snapshot, a directory tombstone is written.
func (s *Store) deleteSubtree(path string, tombstone bool) error {
	prefix := path + "/"
	if _, err := s.db.Exec(`DELETE FROM upper_files WHERE path=? OR path LIKE ? ESCAPE '\'`, path, escapeLike(prefix)+"%"); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM upper_dirs WHERE path=? OR path LIKE ? ESCAPE '\'`, path, escapeLike(prefix)+"%"); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM removed WHERE path=? OR path LIKE ? ESCAPE '\'`, path, escapeLike(prefix)+"%"); err != nil {
		return err
	}
	if !tombstone {
		return nil
	}
	snap := s.Snapshot()
	if snap == nil {
		return nil
	}
	found := false
	for p := range snap.Entries {
		if isUnder(p, path) {
			found = true
			break
		}
	}
	if found {
		_, err := s.db.Exec(`INSERT INTO removed(path,kind) VALUES(?,'dir') ON CONFLICT(path) DO UPDATE SET kind='dir'`, path)
		return err
	}
	return nil
}

func (s *Store) Revert(paths []string) error {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	for _, p := range paths {
		if p == "" {
			for _, q := range []string{
				`DELETE FROM upper_files`, `DELETE FROM upper_dirs`,
				`DELETE FROM removed`, `DELETE FROM conflicts`,
			} {
				if _, err := s.db.Exec(q); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.deleteSubtree(p, false); err != nil {
			return err
		}
		if _, err := s.db.Exec(`DELETE FROM conflicts WHERE path=? OR path LIKE ? ESCAPE '\'`, p, escapeLike(p)+"/%"); err != nil {
			return err
		}
	}
	return nil
}

// Change describes a working-copy difference against the server snapshot.
type Change struct {
	Path     string
	Status   string // A, M, D
	Conflict bool
}

func (s *Store) conflictPaths() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT path FROM conflicts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	return out, rows.Err()
}

func (s *Store) Status() ([]Change, error) {
	snap := s.Snapshot()
	conf, err := s.conflictPaths()
	if err != nil {
		return nil, err
	}
	changes := map[string]Change{}
	upperSet := map[string]bool{}
	rows, err := s.db.Query(`SELECT path,mode,sha FROM upper_files`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, sha string
		var mode uint32
		if err := rows.Scan(&p, &mode, &sha); err != nil {
			rows.Close()
			return nil, err
		}
		st := "M"
		if snap != nil {
			if e, ok := snap.Entries[p]; !ok || e.IsDir() {
				st = "A"
			} else if e.SHA == sha && e.Mode == mode {
				continue
			}
		} else {
			st = "A"
		}
		upperSet[p] = true
		changes[p] = Change{Path: p, Status: st, Conflict: conf[p]}
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT path,kind FROM removed`)
	if err != nil {
		return nil, err
	}
	var removedDirs []string
	for rows.Next() {
		var p, kind string
		if err := rows.Scan(&p, &kind); err != nil {
			rows.Close()
			return nil, err
		}
		if snap != nil {
			if _, ok := snap.Entries[p]; !ok {
				continue
			}
		} else {
			continue
		}
		changes[p] = Change{Path: p, Status: "D", Conflict: conf[p]}
		if kind == "dir" {
			removedDirs = append(removedDirs, p)
		}
	}
	rows.Close()
	out := make([]Change, 0, len(changes))
	for p, ch := range changes {
		hidden := false
		if !upperSet[p] {
			for _, d := range removedDirs {
				if p != d && isUnder(p, d) {
					hidden = true
					break
				}
			}
		}
		if !hidden {
			out = append(out, ch)
		}
	}
	for p := range conf {
		found := false
		for _, ch := range out {
			if ch.Path == p {
				found = true
				break
			}
		}
		if !found {
			out = append(out, Change{Path: p, Status: "C", Conflict: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ChangedFiles expands directory deletions into file paths.
func (s *Store) ChangedFiles() (map[string]string, error) {
	changes, err := s.Status()
	if err != nil {
		return nil, err
	}
	snap := s.Snapshot()
	out := map[string]string{}
	for _, ch := range changes {
		out[ch.Path] = ch.Status
		if ch.Status == "D" && snap != nil {
			if e, ok := snap.Entries[ch.Path]; ok && e.IsDir() {
				prefix := ch.Path + "/"
				expanded := 0
				for p, be := range snap.Entries {
					if strings.HasPrefix(p, prefix) && !be.IsDir() {
						out[p] = "D"
						expanded++
					}
				}
				if expanded > 0 {
					delete(out, ch.Path)
				}
				// With no files, keep the directory entry itself so commit can
				// delete an empty tree entry (normally impossible in Git).
			}
		}
	}
	return out, nil
}
