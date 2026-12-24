package sync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mist-drive-desktop/internal/settings"
)

// killAPI blocks forever on one key, so the pass never ends (like a killed
// app), or reports a failure after the upload went through (lost reply).
type killAPI struct {
	*fakeAPI
	key     string
	reached chan struct{}
	lostAck bool
}

func (k *killAPI) block(key string) {
	if key == k.key {
		close(k.reached)
		select {}
	}
}

func (k *killAPI) UploadFile(local, key string, n int) error {
	k.block(key)
	err := k.fakeAPI.UploadFile(local, key, n)
	if k.lostAck {
		return errors.New("502")
	}
	return err
}

func (k *killAPI) DownloadFile(key, dest string) error {
	k.block(key)
	return k.fakeAPI.DownloadFile(key, dest)
}

// syncedPair returns a root where a.txt and b.txt are synced as "v1".
func syncedPair(t *testing.T) (*fakeAPI, *Engine, string) {
	t.Helper()
	root := mkRoot(t)
	api := &fakeAPI{}
	write(t, filepath.Join(root, "a.txt"), "v1")
	write(t, filepath.Join(root, "b.txt"), "v1")
	eng := newTestEngine(t, api, []settings.SyncFolder{{Local: root, RemotePrefix: "p/", Enabled: true}})
	pass(eng)
	pass(eng)
	return api, eng, root
}

// killAt runs a pass that dies on key and returns the relaunched engine.
func killAt(api *fakeAPI, eng *Engine, key string) *Engine {
	k := &killAPI{fakeAPI: api, key: key, reached: make(chan struct{})}
	eng.SetAPI(k)
	go pass(eng)
	<-k.reached
	return New(api, eng.st, nil)
}

func wantFiles(t *testing.T, root string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := want[e.Name()]; !ok {
			t.Errorf("unexpected file %q", e.Name())
		}
	}
	for name, data := range want {
		if got := read(t, filepath.Join(root, name)); got != data {
			t.Errorf("%s = %q, want %q", name, got, data)
		}
	}
}

func TestKilledMidUploadsNoFalseConflict(t *testing.T) {
	api, eng, root := syncedPair(t)
	write(t, filepath.Join(root, "a.txt"), "v2 edited")
	write(t, filepath.Join(root, "b.txt"), "v2 edited")
	eng = killAt(api, eng, "p/b.txt")
	n := len(api.downloads)
	pass(eng)
	wantFiles(t, root, map[string]string{"a.txt": "v2 edited", "b.txt": "v2 edited"})
	if len(api.downloads) != n {
		t.Errorf("a.txt was already recorded, downloaded %v", api.downloads[n:])
	}
}

func TestKilledMidDownloadsNoFalseConflict(t *testing.T) {
	api, eng, root := syncedPair(t)
	api.put("p/a.txt", []byte("v2 remote"))
	api.put("p/b.txt", []byte("v2 remote"))
	eng = killAt(api, eng, "p/b.txt")
	pass(eng)
	wantFiles(t, root, map[string]string{"a.txt": "v2 remote", "b.txt": "v2 remote"})
}

func TestKilledThenSameSizeEditUploads(t *testing.T) {
	api, eng, root := syncedPair(t)
	write(t, filepath.Join(root, "a2.txt"), "AAAA")
	write(t, filepath.Join(root, "b.txt"), "v2 edited")
	eng = killAt(api, eng, "p/b.txt")
	write(t, filepath.Join(root, "a2.txt"), "BBBB")
	pass(eng)
	if got := string(api.objs["p/a2.txt"]); got != "BBBB" {
		t.Fatalf("remote = %q, the edit was lost", got)
	}
}

func TestKilledThenLocalDeletePropagates(t *testing.T) {
	api, eng, root := syncedPair(t)
	write(t, filepath.Join(root, "a2.txt"), "AAAA")
	write(t, filepath.Join(root, "b.txt"), "v2 edited")
	eng = killAt(api, eng, "p/b.txt")
	if err := os.Remove(filepath.Join(root, "a2.txt")); err != nil {
		t.Fatal(err)
	}
	pass(eng)
	wantFiles(t, root, map[string]string{"a.txt": "v1", "b.txt": "v2 edited"})
	if _, ok := api.objs["p/a2.txt"]; ok {
		t.Fatal("deleted file still on the remote")
	}
}

func TestLostUploadReplyNoFalseConflict(t *testing.T) {
	api, eng, root := syncedPair(t)
	write(t, filepath.Join(root, "a.txt"), "v2 edited")
	eng.SetAPI(&killAPI{fakeAPI: api, lostAck: true})
	pass(eng)
	eng.SetAPI(api)
	pass(eng)
	wantFiles(t, root, map[string]string{"a.txt": "v2 edited", "b.txt": "v1"})
	n := len(api.uploaded)
	pass(eng)
	if len(api.uploaded) != n {
		t.Fatal("adopted file must be settled")
	}
}

func TestSameContent(t *testing.T) {
	dir := t.TempDir()
	big := make([]byte, 200<<10)
	diff := append([]byte(nil), big...)
	diff[len(diff)-1] = 1
	for _, tc := range []struct {
		name string
		a, b []byte
		want bool
	}{
		{"empty", nil, nil, true},
		{"equal", big, big, true},
		{"last byte", big, diff, false},
		{"size", big, big[1:], false},
		{"exact buffer", big[:64<<10], big[:64<<10], true},
	} {
		pa, pb := filepath.Join(dir, "a"), filepath.Join(dir, "b")
		write(t, pa, string(tc.a))
		write(t, pb, string(tc.b))
		if got, err := sameContent(pa, pb); err != nil || got != tc.want {
			t.Errorf("%s: got %v, %v", tc.name, got, err)
		}
	}
}
