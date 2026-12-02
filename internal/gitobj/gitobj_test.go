package gitobj

import "testing"

func TestBlobHashKnownValues(t *testing.T) {
	cases := map[string]string{
		"":      "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391",
		"hello": "b6fc4c620b67d95f953a5c1c1230aaab5db5a1b0",
	}
	for content, want := range cases {
		if got := BlobHash([]byte(content)); got != want {
			t.Fatalf("BlobHash(%q) = %s, want %s", content, got, want)
		}
	}
}

func TestModeRoundTrip(t *testing.T) {
	for _, mode := range []uint32{ModeDir, ModeFile, ModeExec, ModeSymlink, ModeSubmodule} {
		got, err := ParseMode(FormatMode(mode))
		if err != nil || got != mode {
			t.Fatalf("mode %o round-trip: got %o, %v", mode, got, err)
		}
	}
}
