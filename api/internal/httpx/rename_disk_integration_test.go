//go:build integration

package httpx_test

import (
	"bytes"
	"context"
	"testing"
)

// A refused rename must leave no lock behind, whatever the disk state.
func TestIntegration_RenameNoDiskSpace(t *testing.T) {
	f := newFixture(t, 50<<20)
	if err := f.s3c.PutObject(context.Background(), f.user.Bucket(), "Docs/a.txt", bytes.NewReader([]byte("a")), 1, "text/plain", nil); err != nil {
		t.Fatal(err)
	}
	body := map[string]string{"path": "Docs", "newName": "New"}
	const all = int64(1) << 60 // another copy holding the whole disk
	f.srv.HoldDisk(all)
	if r := f.do(t, "POST", "/api/files/rename", body); r.StatusCode != 507 {
		t.Fatalf("full disk: want 507, got %d", r.StatusCode)
	}
	f.srv.HoldDisk(-all)
	if r := f.do(t, "POST", "/api/files/rename", body); r.StatusCode != 202 {
		t.Fatalf("after release: want 202, got %d", r.StatusCode)
	}
	f.waitForRenameDone(t, "Docs")
	if !f.hasKey(t, "", "New/a.txt") {
		t.Fatal("file not renamed")
	}
}
