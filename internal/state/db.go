package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gitlite/internal/gitobj"
	"gitlite/internal/remote"
)

type Entry struct {
	Path string
	Kind string // blob, tree, commit
	Mode uint32
	SHA  string
	Size int64
}

func (e Entry) IsDir() bool { return e.Kind == "tree" || e.Mode&0170000 == 0040000 }

type Snapshot struct {
	Commit    string
	Tree      string
	Time      time.Time
	Message   string
	Entries   map[string]Entry
	Children  map[string][]string // directory -> direct child names
	TotalSize int64
}

type Store struct {
	dir   string
	db    *sql.DB
	cache *BlobCache

	mu   sync.RWMutex
	snap *Snapshot

	nsMu      sync.Mutex
	pathLocks [256]sync.Mutex
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS base_entries (
		path TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		mode INTEGER NOT NULL,
		sha TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS upper_files (
		path TEXT PRIMARY KEY,
		mode INTEGER NOT NULL,
		content BLOB NOT NULL,
		sha TEXT NOT NULL,
		mtime_ns INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS upper_dirs (
		path TEXT PRIMARY KEY,
		mtime_ns INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS removed (
		path TEXT PRIMARY KEY,
		kind TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS conflicts (
		path TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		base_sha TEXT, base_mode INTEGER, base_content BLOB,
		local_sha TEXT, local_mode INTEGER, local_content BLOB,
		remote_sha TEXT, remote_mode INTEGER, remote_content BLOB,
		created_ns INTEGER NOT NULL
	)`,
}

func Open(dir string, client *remote.Client) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	blobDir := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blobDir, 0700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dir, "state.db") +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	_ = os.Chmod(filepath.Join(dir, "state.db"), 0600)
	s := &Store{
		dir:   dir,
		db:    db,
		cache: NewBlobCache(blobDir, client),
	}
	if err := s.loadSnapshot(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error      { return s.db.Close() }
func (s *Store) Dir() string       { return s.dir }
func (s *Store) Cache() *BlobCache { return s.cache }

func (s *Store) Snapshot() *Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap
}

func (s *Store) HasBase() bool {
	sn := s.Snapshot()
	return sn != nil && sn.Commit != ""
}

func (s *Store) Meta(k string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

func (s *Store) SetMeta(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

func (s *Store) loadSnapshot() error {
	snap := &Snapshot{Entries: map[string]Entry{}, Children: map[string][]string{}}
	for k, dst := range map[string]*string{
		"base_commit":  &snap.Commit,
		"base_tree":    &snap.Tree,
		"base_message": &snap.Message,
	} {
		if v, err := s.Meta(k); err != nil {
			return err
		} else {
			*dst = v
		}
	}
	if v, err := s.Meta("base_time"); err == nil && v != "" {
		snap.Time, _ = time.Parse(time.RFC3339Nano, v)
	}
	rows, err := s.db.Query(`SELECT path,kind,mode,sha,size FROM base_entries`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.Path, &e.Kind, &e.Mode, &e.SHA, &e.Size); err != nil {
			return err
		}
		snap.Entries[e.Path] = e
	}
	if err := rows.Err(); err != nil {
		return err
	}
	snap.reindex()
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
	return nil
}

func (sn *Snapshot) reindex() {
	sn.Children = map[string][]string{}
	for p, e := range sn.Entries {
		parent, name := splitPath(p)
		sn.Children[parent] = append(sn.Children[parent], name)
		if e.Kind == "blob" {
			sn.TotalSize += e.Size
		}
	}
	for parent := range sn.Children {
		sort.Strings(sn.Children[parent])
	}
}

func splitPath(p string) (parent, name string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	return p[:i], p[i+1:]
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func isUnder(p, dir string) bool {
	if dir == "" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func relUnder(p, dir string) string {
	if dir == "" {
		return p
	}
	return strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
}

// SetBase replaces the server snapshot in one transaction and swaps the
// in-memory view afterwards.
func (s *Store) SetBase(cm *remote.Commit, tree []remote.TreeEntry) error {
	entries := entriesFromTree(tree)
	snap := snapshotFrom(cm, entries)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeBaseTx(tx, snap); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
	return nil
}

func entriesFromTree(tree []remote.TreeEntry) map[string]Entry {
	entries := make(map[string]Entry, len(tree))
	for _, te := range tree {
		mode, _ := gitobj.ParseMode(te.Mode)
		if te.Type == "tree" || mode&0170000 == 0040000 {
			mode = gitobj.ModeDir
		}
		if mode == 0 {
			mode = gitobj.ModeFile
		}
		kind := te.Type
		if kind == "" {
			kind = gitobj.TypeForMode(mode)
		}
		entries[te.Path] = Entry{Path: te.Path, Kind: kind, Mode: mode, SHA: te.SHA, Size: te.Size}
	}
	ensureParentDirs(entries)
	return entries
}

func snapshotFrom(cm *remote.Commit, entries map[string]Entry) *Snapshot {
	snap := &Snapshot{
		Commit:  cm.SHA,
		Tree:    cm.Tree,
		Time:    cm.Author.Date,
		Message: cm.Message,
		Entries: entries,
	}
	if snap.Time.IsZero() {
		snap.Time = time.Now().UTC()
	}
	snap.reindex()
	return snap
}

func writeBaseTx(tx *sql.Tx, snap *Snapshot) error {
	if _, err := tx.Exec(`DELETE FROM base_entries`); err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO base_entries(path,kind,mode,sha,size) VALUES(?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, e := range snap.Entries {
		if _, err := stmt.Exec(e.Path, e.Kind, e.Mode, e.SHA, e.Size); err != nil {
			return err
		}
	}
	meta := map[string]string{
		"base_commit":  snap.Commit,
		"base_tree":    snap.Tree,
		"base_time":    snap.Time.Format(time.RFC3339Nano),
		"base_message": snap.Message,
	}
	for k, v := range meta {
		if _, err := tx.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v); err != nil {
			return err
		}
	}
	return nil
}

func ensureParentDirs(entries map[string]Entry) {
	for p := range entries {
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			parent := strings.Join(parts[:i], "/")
			if _, ok := entries[parent]; !ok {
				entries[parent] = Entry{Path: parent, Kind: "tree", Mode: gitobj.ModeDir}
			}
		}
	}
}

// PruneClean removes upper entries that are identical to the current base.
// Conflicted paths are never pruned.
func (s *Store) PruneClean(exclude map[string]bool) error {
	snap := s.Snapshot()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT path,mode,sha FROM upper_files`)
	if err != nil {
		return err
	}
	type up struct {
		path string
		mode uint32
		sha  string
	}
	var ups []up
	for rows.Next() {
		var u up
		if err := rows.Scan(&u.path, &u.mode, &u.sha); err != nil {
			rows.Close()
			return err
		}
		ups = append(ups, u)
	}
	rows.Close()
	for _, u := range ups {
		if exclude[u.path] {
			continue
		}
		if e, ok := snap.Entries[u.path]; ok && !e.IsDir() && e.SHA == u.sha && e.Mode == u.mode {
			if _, err := tx.Exec(`DELETE FROM upper_files WHERE path=?`, u.path); err != nil {
				return err
			}
		}
	}
	rows, err = tx.Query(`SELECT path,kind FROM removed`)
	if err != nil {
		return err
	}
	type rm struct{ path, kind string }
	var rms []rm
	for rows.Next() {
		var r rm
		if err := rows.Scan(&r.path, &r.kind); err != nil {
			rows.Close()
			return err
		}
		rms = append(rms, r)
	}
	rows.Close()
	for _, r := range rms {
		if exclude[r.path] {
			continue
		}
		if _, ok := snap.Entries[r.path]; !ok {
			if _, err := tx.Exec(`DELETE FROM removed WHERE path=?`, r.path); err != nil {
				return err
			}
		}
	}
	rows, err = tx.Query(`SELECT path FROM upper_dirs`)
	if err != nil {
		return err
	}
	var dirs []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		dirs = append(dirs, p)
	}
	rows.Close()
	for _, p := range dirs {
		if e, ok := snap.Entries[p]; ok && e.IsDir() {
			if _, err := tx.Exec(`DELETE FROM upper_dirs WHERE path=?`, p); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) pathLock(p string) func() {
	h := uint32(2166136261)
	for i := 0; i < len(p); i++ {
		h ^= uint32(p[i])
		h *= 16777619
	}
	mu := &s.pathLocks[h%uint32(len(s.pathLocks))]
	mu.Lock()
	return mu.Unlock
}

// lockAllPaths acquires every striped content lock. Callers must hold nsMu
// first, which is the established lock order (nsMu -> path locks).
func (s *Store) lockAllPaths() func() {
	for i := range s.pathLocks {
		s.pathLocks[i].Lock()
	}
	return func() {
		for i := len(s.pathLocks) - 1; i >= 0; i-- {
			s.pathLocks[i].Unlock()
		}
	}
}
