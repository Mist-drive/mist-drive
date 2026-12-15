package httpx

import (
	"testing"
	"time"

	"github.com/yann/mist-drive/api/internal/s3x"
)

func TestTrashKeyRoundTrip(t *testing.T) {
	at := time.UnixMilli(1765800000123)
	key := trashKey(at, "/Docs/sub/a.txt")
	if key != ".trash/1765800000123/Docs/sub/a.txt" {
		t.Fatalf("key = %q", key)
	}
	if ms, orig, ok := parseTrashKey(key); !ok || ms != at.UnixMilli() || orig != "Docs/sub/a.txt" {
		t.Fatalf("parse = %d %q %v", ms, orig, ok)
	}
	for _, k := range []string{"Docs/a.txt", ".trash/a.txt", ".trash/x/a.txt", ".trash/123/", ".trash/123", "Docs/.trash/123/a"} {
		if _, _, ok := parseTrashKey(k); ok {
			t.Errorf("%q wrongly seen as trash", k)
		}
	}
}

func TestInTrash(t *testing.T) {
	for p, want := range map[string]bool{
		".trash": true, ".trash/": true, "/.trash/1/a": true, "./.trash/1/a": true, "a/../.trash/b": true,
		".trash2/a": false, "Docs/.trash/a": false, "": false,
	} {
		if got := inTrash(p); got != want {
			t.Errorf("inTrash(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSelectTrash(t *testing.T) {
	trash := []s3x.ObjectInfo{
		{Key: ".trash/1/Docs/a.txt"}, {Key: ".trash/3/Docs/a.txt"}, {Key: ".trash/2/Docs/a.txt"},
		{Key: ".trash/1/Docs/sub/b.txt"}, {Key: ".trash/1/Docs2/c.txt"},
	}
	if got := selectTrash(trash, "Docs/a.txt", 2); len(got) != 1 || got[0].Key != ".trash/2/Docs/a.txt" {
		t.Fatalf("single = %v", got)
	}
	folder := selectTrash(trash, "Docs", 0)
	if len(folder) != 4 {
		t.Fatalf("folder = %v", folder)
	}
	newest := newestOnly(folder)
	if len(newest) != 2 || newest[0].Key != ".trash/3/Docs/a.txt" || newest[1].Key != ".trash/1/Docs/sub/b.txt" {
		t.Fatalf("newest = %v", newest)
	}
}

func TestRestoreName(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	taken := map[string]bool{"Docs/a.txt": true, "Docs/b.txt": true, "Docs/b (restored 2026-12-15).txt": true}
	for key, want := range map[string]string{
		"Docs/free.txt": "Docs/free.txt",
		"Docs/a.txt":    "Docs/a (restored 2026-12-15).txt",
		"Docs/b.txt":    "Docs/b (restored 2026-12-15 2).txt",
	} {
		if got := restoreName(key, taken, now); got != want {
			t.Errorf("restoreName(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestTryProcessing(t *testing.T) {
	srv := &Server{}
	if !srv.tryProcessing("u1", "docs") || srv.tryProcessing("u1", "docs") || srv.tryProcessing("u1", "docs/a") {
		t.Fatal("want first call only to win")
	}
	srv.removeProcessing("u1", "docs")
	if !srv.tryProcessing("u1", "docs") {
		t.Fatal("not released")
	}
}

func TestProcessingLocksParentsAndChildren(t *testing.T) {
	s := &Server{}
	s.AddProcessing("u", "Docs/sub/big.bin")
	for _, p := range []string{"Docs", "Docs/sub", "Docs/sub/big.bin", "Docs/sub/big.bin/x"} {
		if s.tryProcessing("u", p) {
			t.Errorf("%s: must be blocked", p)
		}
	}
	for _, p := range []string{"Do", "Docs/su", "Docs/other.txt"} {
		if s.isProcessingBlocked("u", p) {
			t.Errorf("%s: must be free", p)
		}
	}
	s.RemoveProcessing("u", "Docs/sub/big.bin")
	if !s.tryProcessing("u", "Docs") {
		t.Error("Docs must be free once the child is done")
	}
}
