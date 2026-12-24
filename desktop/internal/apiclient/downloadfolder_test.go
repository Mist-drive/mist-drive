package apiclient

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A cut stream must fail and leave nothing behind, not a broken zip.
func TestDownloadFolderCutStreamLeavesNoFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := New(srv.URL, "tok", "dev").DownloadFolder("x/", filepath.Join(dir, "f.zip")); err == nil {
		t.Fatal("cut stream must be an error")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("leftovers: %v", entries)
	}
}
