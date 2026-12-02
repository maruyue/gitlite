package state

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

type FileVersion struct {
	Exists  bool
	SHA     string
	Mode    uint32
	Size    int64
	Content []byte
}

type Conflict struct {
	Path    string
	Kind    string
	Base    FileVersion
	Local   FileVersion
	Remote  FileVersion
	Created time.Time
}

func (s *Store) addConflict(path, kind string, base, local, remote *FileVersion) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := addConflictTx(tx, path, kind, base, local, remote); err != nil {
		return err
	}
	return tx.Commit()
}

func addConflictTx(tx *sql.Tx, path, kind string, base, local, remote *FileVersion) error {
	b := normVersion(base)
	l := normVersion(local)
	r := normVersion(remote)
	_, err := tx.Exec(`INSERT INTO conflicts(
		path,kind,base_sha,base_mode,base_content,
		local_sha,local_mode,local_content,
		remote_sha,remote_mode,remote_content,created_ns)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET
		kind=excluded.kind,base_sha=excluded.base_sha,base_mode=excluded.base_mode,base_content=excluded.base_content,
		local_sha=excluded.local_sha,local_mode=excluded.local_mode,local_content=excluded.local_content,
		remote_sha=excluded.remote_sha,remote_mode=excluded.remote_mode,remote_content=excluded.remote_content,
		created_ns=excluded.created_ns`,
		path, kind,
		b.SHA, b.Mode, blobOrNil(b),
		l.SHA, l.Mode, blobOrNil(l),
		r.SHA, r.Mode, blobOrNil(r),
		time.Now().UnixNano())
	return err
}

func normVersion(v *FileVersion) FileVersion {
	if v == nil {
		return FileVersion{}
	}
	return *v
}

func blobOrNil(v FileVersion) any {
	if !v.Exists {
		return nil
	}
	return v.Content
}

func (s *Store) loadConflict(path string) (*Conflict, error) {
	var c Conflict
	var baseSHA, localSHA, remoteSHA sql.NullString
	var baseMode, localMode, remoteMode sql.NullInt64
	var baseData, localData, remoteData []byte
	var ns int64
	err := s.db.QueryRow(`SELECT path,kind,base_sha,base_mode,base_content,
		local_sha,local_mode,local_content,remote_sha,remote_mode,remote_content,created_ns
		FROM conflicts WHERE path=?`, path).Scan(
		&c.Path, &c.Kind,
		&baseSHA, &baseMode, &baseData,
		&localSHA, &localMode, &localData,
		&remoteSHA, &remoteMode, &remoteData,
		&ns)
	if err != nil {
		return nil, err
	}
	c.Created = time.Unix(0, ns)
	fillVersion := func(v *FileVersion, sha sql.NullString, mode sql.NullInt64, data []byte) {
		if sha.Valid || data != nil {
			v.Exists = true
			v.SHA = sha.String
			v.Mode = uint32(mode.Int64)
			v.Content = data
			v.Size = int64(len(data))
		}
	}
	fillVersion(&c.Base, baseSHA, baseMode, baseData)
	fillVersion(&c.Local, localSHA, localMode, localData)
	fillVersion(&c.Remote, remoteSHA, remoteMode, remoteData)
	return &c, nil
}

func (s *Store) Conflicts() ([]Conflict, error) {
	rows, err := s.db.Query(`SELECT path,kind,
		base_sha,base_mode,length(base_content),
		local_sha,local_mode,length(local_content),
		remote_sha,remote_mode,length(remote_content),created_ns
		FROM conflicts ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conflict
	for rows.Next() {
		var c Conflict
		var baseSHA, localSHA, remoteSHA sql.NullString
		var baseMode, localMode, remoteMode, baseSize, localSize, remoteSize sql.NullInt64
		var ns int64
		if err := rows.Scan(&c.Path, &c.Kind,
			&baseSHA, &baseMode, &baseSize,
			&localSHA, &localMode, &localSize,
			&remoteSHA, &remoteMode, &remoteSize, &ns); err != nil {
			return nil, err
		}
		c.Created = time.Unix(0, ns)
		fillMeta := func(v *FileVersion, sha sql.NullString, mode sql.NullInt64, size sql.NullInt64) {
			if sha.Valid {
				v.Exists = true
				v.SHA = sha.String
				v.Mode = uint32(mode.Int64)
				v.Size = size.Int64
			}
		}
		fillMeta(&c.Base, baseSHA, baseMode, baseSize)
		fillMeta(&c.Local, localSHA, localMode, localSize)
		fillMeta(&c.Remote, remoteSHA, remoteMode, remoteSize)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ResolveConflict(path string, theirs bool) error {
	c, err := s.loadConflict(path)
	if err != nil {
		return err
	}
	if theirs {
		unlock := s.pathLock(path)
		defer unlock()
		if _, err := s.db.Exec(`DELETE FROM upper_files WHERE path=?`, path); err != nil {
			return err
		}
		if _, err := s.db.Exec(`DELETE FROM removed WHERE path=?`, path); err != nil {
			return err
		}
	}
	_ = c
	_, err = s.db.Exec(`DELETE FROM conflicts WHERE path=?`, path)
	return err
}

func (s *Store) ConflictText(path string) (string, error) {
	c, err := s.loadConflict(path)
	if err != nil {
		return "", err
	}
	var out string
	out += fmt.Sprintf("conflict: %s (%s)\n", c.Path, c.Kind)
	out += "-- base -> local --\n"
	if c.Base.Exists && c.Local.Exists {
		out += UnifiedDiff("a/"+path, "b/"+path, c.Base.Content, c.Local.Content)
	} else {
		out += describeVersion(c.Base) + " -> " + describeVersion(c.Local) + "\n"
	}
	out += "-- base -> remote --\n"
	if c.Base.Exists && c.Remote.Exists {
		out += UnifiedDiff("base/"+path, "remote/"+path, c.Base.Content, c.Remote.Content)
	} else {
		out += describeVersion(c.Base) + " -> " + describeVersion(c.Remote) + "\n"
	}
	return out, nil
}

func describeVersion(v FileVersion) string {
	if !v.Exists {
		return "deleted"
	}
	return fmt.Sprintf("file (%d bytes, %s)", v.Size, shortSHA(v.SHA))
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

// localVersion returns the local working-copy state for a path.
func (s *Store) localVersion(path string) (*FileVersion, error) {
	if data, ok, err := s.upperContent(path); err != nil {
		return nil, err
	} else if ok {
		m, err := s.upperMeta(path)
		if err != nil {
			return nil, err
		}
		return &FileVersion{Exists: true, SHA: m.SHA, Mode: m.Mode, Size: int64(len(data)), Content: data}, nil
	}
	if kind, ok, err := s.removedKind(path); err != nil {
		return nil, err
	} else if ok {
		_ = kind
		return &FileVersion{}, nil
	}
	return nil, nil
}

func (s *Store) baseVersion(ctx context.Context, path string) (*FileVersion, error) {
	snap := s.Snapshot()
	if snap == nil {
		return nil, nil
	}
	e, ok := snap.Entries[path]
	if !ok || e.IsDir() || e.Kind == "commit" {
		return nil, nil
	}
	data, err := s.cache.Get(ctx, e.SHA)
	if err != nil {
		return nil, err
	}
	return &FileVersion{Exists: true, SHA: e.SHA, Mode: e.Mode, Size: e.Size, Content: data}, nil
}

func (s *Store) remoteVersion(ctx context.Context, e Entry) (*FileVersion, error) {
	if e.IsDir() || e.Kind == "commit" {
		return &FileVersion{}, nil
	}
	data, err := s.cache.Get(ctx, e.SHA)
	if err != nil {
		return nil, err
	}
	return &FileVersion{Exists: true, SHA: e.SHA, Mode: e.Mode, Size: e.Size, Content: data}, nil
}

func sortedConflictPaths(cs []Conflict) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Path)
	}
	sort.Strings(out)
	return out
}
