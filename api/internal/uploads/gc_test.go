package uploads

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creativeyann17/go-docstore"
	"github.com/yann/mist-drive/api/internal/quota"
	"github.com/yann/mist-drive/api/internal/s3x"
)

func TestGCReleasesReservation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	s3c, err := s3x.New(host, "key", "secret", false, host)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ds, err := docstore.Open(filepath.Join(dir, "mist.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	store, err := NewStore(ds, dir)
	if err != nil {
		t.Fatal(err)
	}
	res := quota.New()
	for id, age := range map[string]time.Duration{"stale": 2 * time.Hour, "fresh": 0} {
		res.TryReserve("u1", 100, 0, 1000)
		if err := store.Save(&State{UserID: "u1", UploadID: id, Bucket: "bucket", Key: id, Size: 100, CreatedAt: time.Now().Add(-age)}); err != nil {
			t.Fatal(err)
		}
	}
	release := func(st *State) { res.Release(st.UserID, st.Size) }
	if n := GC(context.Background(), store, s3c, time.Hour, release); n != 1 {
		t.Fatalf("reclaimed %d, want 1", n)
	}
	if got := res.Get("u1"); got != 100 {
		t.Fatalf("reserved %d, want 100 (fresh upload only)", got)
	}
}
