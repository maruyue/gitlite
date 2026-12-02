package state

import (
	"bytes"
	"context"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

func isBinary(data []byte) bool {
	if len(data) > 8000 {
		data = data[:8000]
	}
	return bytes.IndexByte(data, 0) >= 0
}

// UnifiedDiff renders a git-style unified diff between two file versions.
func UnifiedDiff(from, to string, a, b []byte) string {
	if isBinary(a) || isBinary(b) {
		return "Binary files " + from + " and " + to + " differ\n"
	}
	ud := difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(a)),
		B:        difflib.SplitLines(string(b)),
		FromFile: from,
		ToFile:   to,
		Context:  3,
	}
	s, err := difflib.GetUnifiedDiffString(ud)
	if err != nil {
		return "diff error: " + err.Error() + "\n"
	}
	return s
}

// Diff renders local changes against the server snapshot. paths, if non-empty,
// limits the output to those path prefixes.
func (s *Store) Diff(ctx context.Context, paths []string) (string, error) {
	changes, err := s.Status()
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, ch := range changes {
		if len(paths) > 0 && !matchesAny(ch.Path, paths) {
			continue
		}
		base, err := s.baseVersion(ctx, ch.Path)
		if err != nil {
			return "", err
		}
		local, err := s.localVersion(ch.Path)
		if err != nil {
			return "", err
		}
		var a, b []byte
		if base != nil && base.Exists {
			a = base.Content
		}
		if local != nil && local.Exists {
			b = local.Content
		}
		out.WriteString(UnifiedDiff("a/"+ch.Path, "b/"+ch.Path, a, b))
	}
	return out.String(), nil
}

func matchesAny(path string, filters []string) bool {
	for _, f := range filters {
		if f == "" {
			return true
		}
		f = strings.Trim(f, "/")
		if path == f || strings.HasPrefix(path, f+"/") {
			return true
		}
	}
	return false
}
