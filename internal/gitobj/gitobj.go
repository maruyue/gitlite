// Package gitobj contains the small pieces of Git's data model that a
// GitHub-only client needs: file modes and blob object IDs.
package gitobj

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strconv"
)

const (
	ModeDir       uint32 = 0040000
	ModeFile      uint32 = 0100644
	ModeExec      uint32 = 0100755
	ModeSymlink   uint32 = 0120000
	ModeSubmodule uint32 = 0160000
)

func TypeForMode(mode uint32) string {
	switch mode & 0170000 {
	case 0040000:
		return "tree"
	case 0160000:
		return "commit"
	default:
		return "blob"
	}
}

func FormatMode(mode uint32) string { return strconv.FormatUint(uint64(mode), 8) }

func ParseMode(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mode %q", s)
	}
	return uint32(v), nil
}

// BlobHash computes the Git object ID of a blob without writing it anywhere.
func BlobHash(content []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}
