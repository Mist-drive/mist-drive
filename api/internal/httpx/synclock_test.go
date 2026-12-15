package httpx

import (
	"testing"

	"github.com/yann/mist-drive/api/internal/s3x"
)

func TestTouchesSyncRoot(t *testing.T) {
	objs := []s3x.ObjectInfo{
		{Key: "Docs/.mistsync"}, {Key: "Docs/a.txt"},
		{Key: "work/Notes/.mistsync"}, {Key: "free/b.txt"},
	}
	for prefix, want := range map[string]bool{
		"Docs/":            true,
		"Docs/a.txt/":      true,
		"Docs/.mistsync/":  true,
		"Docs/sub/":        true,
		"Docs":             true, // raw S3 prefix
		"Do":               true, // raw S3 prefix, would match Docs/ too
		"work/":            true, // contains a root
		"/Docs/a.txt/":     true,
		"Docs//a.txt/":     true,
		"./Docs/a.txt/":    true,
		"/":                true, // whole bucket
		"Docs2/":           false,
		"Do/":              false,
		"free/":            false,
		"free/b.txt/":      false,
		"work/other.txt/":  false,
		"free/.mistsync2/": false,
	} {
		if got := touchesSyncRoot(objs, prefix); got != want {
			t.Errorf("touchesSyncRoot(%q) = %v, want %v", prefix, got, want)
		}
	}
}
