package state

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitlite/internal/gitobj"
	"gitlite/internal/remote"
)

type CommitResult struct {
	SHA      string
	Tree     string
	Files    []string
	Deleted  []string
	Statuses map[string]string
}

type UpdateResult struct {
	OldCommit string
	NewCommit string
	Files     []string
	Conflicts []string
	UpToDate  bool
}

type stagedFile struct {
	Path    string
	Status  string
	Mode    uint32
	SHA     string
	Content []byte
	Upload  bool
}

// Commit stages local SQLite changes, uploads only changed blobs, creates the
// tree/commit on the server and fast-forwards the branch ref. There is no
// local git repository and no git binary involved.
func (s *Store) Commit(ctx context.Context, client *remote.Client, branch, message string, filters []string, id remote.Identity) (*CommitResult, error) {
	if strings.TrimSpace(message) == "" {
		return nil, fmt.Errorf("%w: empty commit message", ErrInvalid)
	}
	cs, err := s.Conflicts()
	if err != nil {
		return nil, err
	}
	if len(cs) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrConflict, strings.Join(sortedConflictPaths(cs), ", "))
	}
	if err := s.PruneClean(nil); err != nil {
		return nil, err
	}
	snap := s.Snapshot()
	if snap == nil || snap.Commit == "" {
		return nil, errors.New("working copy has no server snapshot")
	}

	s.nsMu.Lock()
	unlockPaths := s.lockAllPaths()
	changed, err := s.ChangedFiles()
	if err != nil {
		unlockPaths()
		s.nsMu.Unlock()
		return nil, err
	}
	changed = filterChanges(changed, filters)
	if len(changed) == 0 {
		unlockPaths()
		s.nsMu.Unlock()
		return nil, ErrNothing
	}
	var staged []stagedFile
	var deletes []string
	var deleteDirs []string
	seenDelete := map[string]bool{}
	for p, st := range changed {
		switch st {
		case "A", "M":
			data, mode, err := s.ReadFile(ctx, p)
			if err != nil {
				unlockPaths()
				s.nsMu.Unlock()
				return nil, err
			}
			sha := gitobj.BlobHash(data)
			base, hasBase := snap.Entries[p]
			upload := true
			if hasBase && !base.IsDir() && base.Kind == "blob" && base.SHA == sha && base.Mode == mode {
				upload = false
			}
			staged = append(staged, stagedFile{Path: p, Status: st, Mode: mode, SHA: sha, Content: data, Upload: upload})
		case "D":
			base, ok := snap.Entries[p]
			if ok && base.IsDir() {
				expanded := 0
				prefix := p + "/"
				for bp, be := range snap.Entries {
					if strings.HasPrefix(bp, prefix) && !be.IsDir() && !seenDelete[bp] {
						seenDelete[bp] = true
						deletes = append(deletes, bp)
						expanded++
					}
				}
				if expanded == 0 {
					// Only an empty tree entry exists; delete it explicitly.
					deleteDirs = append(deleteDirs, p)
				}
			} else if !seenDelete[p] {
				seenDelete[p] = true
				deletes = append(deletes, p)
			}
		}
	}
	unlockPaths()
	s.nsMu.Unlock()

	if len(staged) == 0 && len(deletes) == 0 && len(deleteDirs) == 0 {
		return nil, ErrNothing
	}
	sort.Slice(staged, func(i, j int) bool { return staged[i].Path < staged[j].Path })
	sort.Strings(deletes)

	var changes []remote.Change
	for _, st := range staged {
		if st.Upload {
			sha, err := client.CreateBlob(ctx, st.Content)
			if err != nil {
				return nil, fmt.Errorf("upload %s: %w", st.Path, err)
			}
			if sha != st.SHA {
				return nil, fmt.Errorf("upload %s: server returned %s, expected %s", st.Path, sha, st.SHA)
			}
			if err := s.cache.Put(sha, st.Content); err != nil {
				return nil, err
			}
		}
		changes = append(changes, remote.Change{
			Path: st.Path,
			Mode: gitobj.FormatMode(st.Mode),
			Type: "blob",
			SHA:  st.SHA,
		})
	}
	for _, p := range deletes {
		changes = append(changes, remote.Change{Path: p, Mode: "100644", Type: "blob", Delete: true})
	}
	for _, p := range deleteDirs {
		changes = append(changes, remote.Change{Path: p, Mode: "040000", Type: "tree", Delete: true})
	}

	treeSHA, err := client.CreateTree(ctx, snap.Tree, changes)
	if err != nil {
		return nil, fmt.Errorf("create tree: %w", err)
	}
	commitSHA, err := client.CreateCommit(ctx, message, treeSHA, []string{snap.Commit}, id)
	if err != nil {
		return nil, fmt.Errorf("create commit: %w", err)
	}
	if err := client.UpdateRef(ctx, branch, commitSHA); err != nil {
		if errors.Is(err, remote.ErrOutOfDate) {
			return nil, fmt.Errorf("commit rejected: the server has newer revisions (run `gitlite update` first): %w", err)
		}
		return nil, fmt.Errorf("update ref: %w", err)
	}

	cm, err := client.GetCommit(ctx, commitSHA)
	if err == nil {
		tree, terr := client.GetTree(ctx, cm.Tree)
		if terr == nil {
			if err := s.SetBase(cm, tree); err != nil {
				return nil, err
			}
		} else {
			if err := s.setBaseFallback(commitSHA, treeSHA, message, id, snap, staged, deletes, deleteDirs); err != nil {
				return nil, err
			}
		}
	} else {
		if err := s.setBaseFallback(commitSHA, treeSHA, message, id, snap, staged, deletes, deleteDirs); err != nil {
			return nil, err
		}
	}
	// Remove exactly the content that was committed. Anything edited while
	// the network calls were running stays in the upper layer.
	s.nsMu.Lock()
	unlockPaths = s.lockAllPaths()
	for _, st := range staged {
		if m, merr := s.upperMeta(st.Path); merr == nil && m.SHA == st.SHA && m.Mode == st.Mode {
			_, _ = s.db.Exec(`DELETE FROM upper_files WHERE path=?`, st.Path)
		}
	}
	for _, p := range append(append([]string{}, deletes...), deleteDirs...) {
		_, _ = s.db.Exec(`DELETE FROM removed WHERE path=?`, p)
	}
	// A directory deletion is expanded to its files above. Clear tombstones
	// for every ancestor of a committed deletion as well: if a directory was
	// deleted and then recreated with new files in the same commit, keeping
	// the old directory tombstone would hide the newly committed base entries.
	for _, p := range deletes {
		for q, _ := splitPath(p); q != ""; q, _ = splitPath(q) {
			_, _ = s.db.Exec(`DELETE FROM removed WHERE path=?`, q)
		}
	}
	unlockPaths()
	s.nsMu.Unlock()
	_ = s.PruneClean(nil)

	files := make([]string, 0, len(staged))
	allDeleted := append(append([]string{}, deletes...), deleteDirs...)
	sort.Strings(allDeleted)
	statuses := make(map[string]string, len(staged)+len(allDeleted))
	for _, st := range staged {
		files = append(files, st.Path)
		statuses[st.Path] = st.Status
	}
	for _, p := range allDeleted {
		statuses[p] = "D"
	}
	return &CommitResult{SHA: commitSHA, Tree: treeSHA, Files: files, Deleted: allDeleted, Statuses: statuses}, nil
}

func (s *Store) setBaseFallback(commitSHA, treeSHA, message string, id remote.Identity, snap *Snapshot, staged []stagedFile, deletes, deleteDirs []string) error {
	entries := make(map[string]Entry, len(snap.Entries))
	for p, e := range snap.Entries {
		entries[p] = e
	}
	for _, st := range staged {
		entries[st.Path] = Entry{Path: st.Path, Kind: "blob", Mode: st.Mode, SHA: st.SHA, Size: int64(len(st.Content))}
	}
	for _, p := range deletes {
		delete(entries, p)
	}
	for _, p := range deleteDirs {
		prefix := p + "/"
		delete(entries, p)
		for ep := range entries {
			if strings.HasPrefix(ep, prefix) {
				delete(entries, ep)
			}
		}
	}
	ensureParentDirs(entries)
	tree := entriesToTree(entries)
	cm := &remote.Commit{
		SHA:     commitSHA,
		Tree:    treeSHA,
		Message: message,
		Author:  id,
	}
	return s.SetBase(cm, tree)
}

func entriesToTree(entries map[string]Entry) []remote.TreeEntry {
	out := make([]remote.TreeEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, remote.TreeEntry{
			Path: e.Path,
			Mode: gitobj.FormatMode(e.Mode),
			Type: e.Kind,
			SHA:  e.SHA,
			Size: e.Size,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func filterChanges(ch map[string]string, filters []string) map[string]string {
	if len(filters) == 0 {
		return ch
	}
	out := map[string]string{}
	for p, st := range ch {
		for _, f := range filters {
			f = strings.Trim(f, "/")
			if f == "" || p == f || strings.HasPrefix(p, f+"/") || strings.HasPrefix(f, p+"/") {
				out[p] = st
				break
			}
		}
	}
	return out
}

// Update moves the server snapshot forward. Uncommitted local changes are
// preserved; overlapping remote changes become SQLite-backed conflicts.
func (s *Store) Update(ctx context.Context, client *remote.Client, branch string, force bool) (*UpdateResult, error) {
	if cs, err := s.Conflicts(); err != nil {
		return nil, err
	} else if len(cs) > 0 {
		return nil, fmt.Errorf("%w: resolve %s first", ErrConflict, strings.Join(sortedConflictPaths(cs), ", "))
	}
	if err := s.PruneClean(nil); err != nil {
		return nil, err
	}
	snap := s.Snapshot()
	if snap == nil || snap.Commit == "" {
		return nil, errors.New("working copy has no server snapshot")
	}
	head, err := client.Head(ctx, branch)
	if err != nil {
		return nil, err
	}
	if head == snap.Commit {
		return &UpdateResult{OldCommit: snap.Commit, NewCommit: snap.Commit, UpToDate: true}, nil
	}
	cm, err := client.GetCommit(ctx, head)
	if err != nil {
		return nil, err
	}
	tree, err := client.GetTree(ctx, cm.Tree)
	if err != nil {
		return nil, err
	}
	newMap := entriesFromTree(tree)
	oldMap := snap.Entries

	local, err := s.ChangedFiles()
	if err != nil {
		return nil, err
	}
	remoteChanged := diffFileMaps(oldMap, newMap)

	conflictSet := map[string]bool{}
	var conflictPaths []string
	if !force {
		for p, lc := range local {
			rc, remoteTouched := remoteChanged[p]
			if !remoteTouched {
				continue
			}
			if lc == "D" && rc == "D" {
				continue
			}
			baseV, err := s.baseVersion(ctx, p)
			if err != nil {
				return nil, err
			}
			localV, err := s.localVersion(p)
			if err != nil {
				return nil, err
			}
			var remoteV *FileVersion
			if ne, ok := newMap[p]; ok && !ne.IsDir() && ne.Kind != "commit" {
				remoteV, err = s.remoteVersion(ctx, ne)
				if err != nil {
					return nil, err
				}
			} else {
				remoteV = &FileVersion{}
			}
			kind := "modify/modify"
			switch {
			case lc == "A" && rc == "A":
				kind = "add/add"
			case lc == "D":
				kind = "delete/modify"
			case rc == "D":
				kind = "modify/delete"
			}
			if err := s.addConflict(p, kind, baseV, localV, remoteV); err != nil {
				return nil, err
			}
			conflictSet[p] = true
			conflictPaths = append(conflictPaths, p)
		}
	}
	if err := s.SetBase(cm, tree); err != nil {
		for p := range conflictSet {
			_, _ = s.db.Exec(`DELETE FROM conflicts WHERE path=?`, p)
		}
		return nil, err
	}
	if err := s.PruneClean(conflictSet); err != nil {
		return nil, err
	}

	files := make([]string, 0, len(remoteChanged))
	for p := range remoteChanged {
		files = append(files, p)
	}
	sort.Strings(files)
	sort.Strings(conflictPaths)
	return &UpdateResult{
		OldCommit: snap.Commit,
		NewCommit: head,
		Files:     files,
		Conflicts: conflictPaths,
	}, nil
}

func diffFileMaps(oldMap, newMap map[string]Entry) map[string]string {
	out := map[string]string{}
	for p, ne := range newMap {
		if ne.IsDir() || ne.Kind == "commit" {
			continue
		}
		if oe, ok := oldMap[p]; !ok {
			out[p] = "A"
		} else if oe.IsDir() || oe.Kind == "commit" || oe.SHA != ne.SHA || oe.Mode != ne.Mode {
			out[p] = "M"
		}
	}
	for p, oe := range oldMap {
		if oe.IsDir() || oe.Kind == "commit" {
			continue
		}
		if _, ok := newMap[p]; !ok {
			out[p] = "D"
		}
	}
	return out
}
