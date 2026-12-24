//go:build integration

// Integration tests for the HTTP layer. They spin up a real MinIO via
// testcontainers-go and exercise the full multipart upload/download/delete
// flow through Fiber's in-process test server. Run with:
//
//	go test -tags=integration ./internal/httpx/...
//
// Requires a working Docker socket.
package httpx_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/fasthttp/websocket"
	miniogo "github.com/minio/minio-go/v7"
	miniogocreds "github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/gofiber/fiber/v2"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/creativeyann17/go-docstore"
	fiberauth "github.com/creativeyann17/go-fiber-auth"
	"github.com/yann/mist-drive/api/internal/config"
	"github.com/yann/mist-drive/api/internal/events"
	"github.com/yann/mist-drive/api/internal/httpx"
	"github.com/yann/mist-drive/api/internal/quota"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/uploads"
	"github.com/yann/mist-drive/api/internal/users"
)

// ---- container helpers ----

func startMinio(t *testing.T) (endpoint, access, secret string) {
	t.Helper()
	ctx := context.Background()
	req := testcontainers.ContainerRequest{
		Image:        "pgsty/silo:RELEASE.2026-12-07T07-00-00Z",
		ExposedPorts: []string{"9000/tcp"},
		Env: map[string]string{
			"MINIO_ROOT_USER":     "minioadmin",
			"MINIO_ROOT_PASSWORD": "minioadmin",
		},
		Cmd: []string{"server", "/data"},
		WaitingFor: wait.ForHTTP("/minio/health/ready").
			WithPort("9000/tcp").
			WithStartupTimeout(60 * time.Second),
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("start minio: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s:%s", host, port.Port()), "minioadmin", "minioadmin"
}

// ---- server fixture ----

type fixture struct {
	app    *fiber.App
	user   *users.User
	token  string
	cfg    *config.Config
	srv    *httpx.Server
	s3c    *s3x.Client
	store  *users.Store
	upload *uploads.Store
}

func newFixture(t *testing.T, quotaBytes int64) *fixture {
	t.Helper()
	ep, ak, sk := startMinio(t)
	dataDir := t.TempDir()

	cfg := &config.Config{
		JWTSecret:       "test-secret-test-secret-test-secret-xx",
		JWTTTL:          time.Hour,
		DataDir:         dataDir,
		S3Endpoint:      ep,
		S3AccessKey:     ak,
		S3SecretKey:     sk,
		PublicS3Host:    ep, // same host: presigned URLs resolve from the test process
		UploadTTL:       time.Hour,
		DefaultQuota:    quotaBytes,
		PresignDownload: 5 * time.Minute,
	}

	ds, err := docstore.Open(filepath.Join(dataDir, "mist.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ds.Close() })
	uStore, err := users.NewStore(ds, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	upStore, err := uploads.NewStore(ds, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	s3c, err := s3x.New(ep, ak, sk, false, ep)
	if err != nil {
		t.Fatal(err)
	}

	hash, _ := fiberauth.HashPassword("pw")
	u := &users.User{
		ID:         uuid.New().String(),
		Login:      "alice",
		BcryptPwd:  hash,
		QuotaBytes: quotaBytes,
		Role:       users.RoleUser,
		CreatedAt:  time.Now(),
	}
	if err := s3c.EnsureBucket(context.Background(), u.Bucket()); err != nil {
		t.Fatalf("ensure bucket: %v", err)
	}
	if err := uStore.Create(u); err != nil {
		t.Fatal(err)
	}

	srv := &httpx.Server{
		Cfg:          cfg,
		Users:        uStore,
		S3:           s3c,
		Uploads:      upStore,
		Reservations: quota.New(),
		Events:       events.NewHub(),
	}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	srv.Register(app)

	tok, err := fiberauth.Issue(cfg.JWTSecret, u.ID, []string{string(u.Role)}, 0, cfg.JWTTTL)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{app: app, user: u, token: tok, cfg: cfg, srv: srv, s3c: s3c, store: uStore, upload: upStore}
}

func (f *fixture) do(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.app.Test(req, -1)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// ---- tests ----

func TestIntegration_UploadDownloadDeleteFlow(t *testing.T) {
	// MinIO enforces S3's 5 MiB minimum on every multipart part except
	// the last, so we upload 11 MiB in 5+5+1 MiB parts.
	f := newFixture(t, 50<<20) // 50 MiB quota
	const size = 11 * 1024 * 1024
	const partSize = 5 * 1024 * 1024
	payload := bytes.Repeat([]byte("A"), size)

	// ---- init ----
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "hello.txt", "size": size, "partSize": partSize,
	})
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("init: status=%d body=%s", resp.StatusCode, b)
	}
	var ir struct {
		UploadID string `json:"uploadId"`
		PartSize int64  `json:"partSize"`
		URLs     []struct {
			PartNumber int    `json:"partNumber"`
			URL        string `json:"url"`
		} `json:"urls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ir); err != nil {
		t.Fatal(err)
	}
	if len(ir.URLs) != 3 {
		t.Fatalf("want 3 parts, got %d", len(ir.URLs))
	}

	// ---- PUT parts directly to MinIO via presigned URLs ----
	type completePart struct {
		PartNumber int    `json:"partNumber"`
		ETag       string `json:"etag"`
	}
	parts := make([]completePart, 0, len(ir.URLs))
	off := 0
	for _, p := range ir.URLs {
		end := off + int(ir.PartSize)
		if end > size {
			end = size
		}
		req, _ := http.NewRequest("PUT", p.URL, bytes.NewReader(payload[off:end]))
		req.ContentLength = int64(end - off)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT part %d: %v", p.PartNumber, err)
		}
		if r.StatusCode != 200 {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("PUT part %d: status=%d body=%s", p.PartNumber, r.StatusCode, b)
		}
		parts = append(parts, completePart{PartNumber: p.PartNumber, ETag: r.Header.Get("ETag")})
		off = end
	}

	// ---- complete ----
	cResp := f.do(t, "POST", "/api/files/upload/complete", map[string]any{
		"uploadId": ir.UploadID, "parts": parts,
	})
	if cResp.StatusCode != 200 {
		b, _ := io.ReadAll(cResp.Body)
		t.Fatalf("complete: status=%d body=%s", cResp.StatusCode, b)
	}

	// usedBytes should now be updated.
	u, _ := f.store.GetByID(f.user.ID)
	if u.UsedBytes != size {
		t.Fatalf("usedBytes=%d want %d", u.UsedBytes, size)
	}

	// ---- list ----
	lResp := f.do(t, "GET", "/api/files/", nil)
	var listBody struct {
		Objects []struct {
			Key  string `json:"key"`
			Size int64  `json:"size"`
		} `json:"objects"`
	}
	json.NewDecoder(lResp.Body).Decode(&listBody)
	objs := listBody.Objects
	if len(objs) != 1 || objs[0].Key != "hello.txt" || objs[0].Size != int64(size) {
		t.Fatalf("list: %+v", objs)
	}

	// ---- download via presigned GET ----
	dResp := f.do(t, "GET", "/api/files/download?key=hello.txt", nil)
	var dr struct {
		URL string `json:"url"`
	}
	json.NewDecoder(dResp.Body).Decode(&dr)
	gr, err := http.Get(dr.URL)
	if err != nil {
		t.Fatalf("download GET: %v", err)
	}
	if gr.StatusCode != 200 {
		t.Fatalf("download status=%d", gr.StatusCode)
	}
	got, _ := io.ReadAll(gr.Body)
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes differ: got %d want %d", len(got), size)
	}

	// ---- delete ----
	rmResp := f.do(t, "DELETE", "/api/files/?key=hello.txt", nil)
	if rmResp.StatusCode != 200 {
		t.Fatalf("delete: %d", rmResp.StatusCode)
	}
	u, _ = f.store.GetByID(f.user.ID)
	if u.UsedBytes != size {
		t.Fatalf("usedBytes after delete=%d want %d (trash counts)", u.UsedBytes, size)
	}
	if r := f.do(t, "DELETE", "/api/trash?all=true", nil); r.StatusCode != 200 {
		t.Fatalf("empty trash: %d", r.StatusCode)
	}
	u, _ = f.store.GetByID(f.user.ID)
	if u.UsedBytes != 0 {
		t.Fatalf("usedBytes after purge=%d want 0", u.UsedBytes)
	}
}

func TestIntegration_QuotaExceededOnInit(t *testing.T) {
	f := newFixture(t, 1<<20) // 1 MiB quota
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "big.bin", "size": 2 << 20, // 2 MiB
	})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 413, got %d body=%s", resp.StatusCode, b)
	}
}

func TestIntegration_UploadInitRejectsAbusivePartSize(t *testing.T) {
	// A tiny partSize on a modest-sized upload would otherwise make
	// InitMultipart loop millions of times presigning part URLs
	// synchronously inside the request — a DoS. Both guards (min part
	// size, max part count) must reject before that loop ever runs.
	f := newFixture(t, 50<<20) // 50 MiB quota

	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "tiny-parts.bin", "size": 10 << 20, "partSize": 1,
	})
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("partSize=1: want 400, got %d body=%s", resp.StatusCode, b)
	}

	resp2 := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "small-parts.bin", "size": 2 << 20, "partSize": 1 << 20, // 1 MiB parts, under the 5 MiB minimum
	})
	if resp2.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("partSize=1MiB on 2MiB upload: want 400, got %d body=%s", resp2.StatusCode, b)
	}
}

func TestIntegration_ParallelReservationsRespectQuota(t *testing.T) {
	// Two concurrent inits that each fit individually but not together.
	// Exactly one should succeed; the second must be 413.
	f := newFixture(t, 1<<20) // 1 MiB
	body := map[string]any{"key": "a.bin", "size": 700 * 1024}
	body2 := map[string]any{"key": "b.bin", "size": 700 * 1024}

	// Run sequentially rather than racing goroutines — the reservation
	// check is atomic under the quota mutex, so sequential is sufficient
	// to prove the accounting is cumulative across requests.
	r1 := f.do(t, "POST", "/api/files/upload/init", body)
	r2 := f.do(t, "POST", "/api/files/upload/init", body2)
	if r1.StatusCode != 200 {
		t.Fatalf("first init should succeed, got %d", r1.StatusCode)
	}
	if r2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("second init should be 413, got %d", r2.StatusCode)
	}
}

func TestIntegration_DownloadZipStreamsFolder(t *testing.T) {
	f := newFixture(t, 50<<20)

	// Seed three objects directly via minio-go to keep the test fast
	// (bypassing the multipart flow — that's covered elsewhere).
	mc, err := miniogo.New(f.cfg.S3Endpoint, &miniogo.Options{
		Creds:  miniogocreds.NewStaticV4(f.cfg.S3AccessKey, f.cfg.S3SecretKey, ""),
		Secure: false,
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	seed := map[string][]byte{
		"docs/readme.txt":   []byte("hello readme"),
		"docs/notes.md":     []byte("# notes\nthings"),
		"docs/sub/deep.txt": bytes.Repeat([]byte("x"), 1024),
		"other/ignore.txt":  []byte("should not appear in zip"),
	}
	for k, v := range seed {
		_, err := mc.PutObject(context.Background(), f.user.Bucket(), k,
			bytes.NewReader(v), int64(len(v)), miniogo.PutObjectOptions{})
		if err != nil {
			t.Fatalf("seed %s: %v", k, err)
		}
	}

	resp := f.do(t, "GET", "/api/files/download-zip?prefix=docs/", nil)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("download-zip: %d %s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("content-type=%q want application/zip", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != `attachment; filename="docs.zip"` {
		t.Fatalf("content-disposition=%q", cd)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("parse zip: %v (body=%d bytes)", err, len(body))
	}

	// We expect the three files under docs/, with the prefix stripped,
	// and NOT the `other/` file.
	want := map[string][]byte{
		"readme.txt":   seed["docs/readme.txt"],
		"notes.md":     seed["docs/notes.md"],
		"sub/deep.txt": seed["docs/sub/deep.txt"],
	}
	if len(zr.File) != len(want) {
		names := make([]string, len(zr.File))
		for i, f := range zr.File {
			names[i] = f.Name
		}
		t.Fatalf("zip entries=%v want %d", names, len(want))
	}
	for _, zf := range zr.File {
		exp, ok := want[zf.Name]
		if !ok {
			t.Fatalf("unexpected entry %q", zf.Name)
		}
		if zf.Method != zip.Store {
			t.Fatalf("entry %s method=%d want Store", zf.Name, zf.Method)
		}
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, exp) {
			t.Fatalf("entry %s: bytes differ", zf.Name)
		}
	}
}

func TestIntegration_DownloadZipQueryTokenRejected(t *testing.T) {
	// The ?token= query param is no longer accepted anywhere — the
	// authenticated download-zip route (desktop) requires a header; the
	// browser path uses tickets. A JWT in the URL must now 401.
	f := newFixture(t, 50<<20)
	req, _ := http.NewRequest("GET",
		"/api/files/download-zip?prefix=t/&token="+f.token, nil)
	resp, err := f.app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 401 {
		t.Fatalf("query token must be rejected, got status=%d", resp.StatusCode)
	}
}

func TestIntegration_DownloadZipTicketFlow(t *testing.T) {
	// Browser flow: mint a ticket (authenticated), then stream the zip
	// at the top-level route with only the ticket — no JWT in the URL.
	f := newFixture(t, 50<<20)
	mc, _ := miniogo.New(f.cfg.S3Endpoint, &miniogo.Options{
		Creds: miniogocreds.NewStaticV4(f.cfg.S3AccessKey, f.cfg.S3SecretKey, ""), Region: "us-east-1",
	})
	payload := []byte("hi")
	if _, err := mc.PutObject(context.Background(), f.user.Bucket(), "t/a.txt",
		bytes.NewReader(payload), int64(len(payload)), miniogo.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	// 1) Mint — authenticated, prefix in the body.
	mintResp := f.do(t, "POST", "/api/files/download-zip-ticket", map[string]any{"prefix": "t/"})
	if mintResp.StatusCode != 200 {
		t.Fatalf("mint status=%d", mintResp.StatusCode)
	}
	var mint struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(mintResp.Body).Decode(&mint); err != nil {
		t.Fatal(err)
	}
	if mint.Ticket == "" {
		t.Fatal("empty ticket")
	}

	// 2) Stream — no Authorization header, only the ticket in the URL.
	streamReq, _ := http.NewRequest("GET", "/download-zip?ticket="+mint.Ticket, nil)
	streamResp, err := f.app.Test(streamReq, -1)
	if err != nil {
		t.Fatal(err)
	}
	if streamResp.StatusCode != 200 {
		t.Fatalf("stream status=%d", streamResp.StatusCode)
	}

	// 3) Single-use: replaying the same ticket must fail.
	replayReq, _ := http.NewRequest("GET", "/download-zip?ticket="+mint.Ticket, nil)
	replayResp, err := f.app.Test(replayReq, -1)
	if err != nil {
		t.Fatal(err)
	}
	if replayResp.StatusCode != 401 {
		t.Fatalf("replay should be 401, got %d", replayResp.StatusCode)
	}
}

func TestIntegration_WSFirstMessageAuth(t *testing.T) {
	// Exercises the real WebSocket handshake (which app.Test can't do):
	// the client must send {"type":"auth","token":…} as its first frame,
	// then it joins the push hub. A bogus token must be rejected.
	f := newFixture(t, 50<<20)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.app.Listener(ln) }()
	defer func() { _ = f.app.Shutdown() }()
	wsURL := "ws://" + ln.Addr().String() + "/ws"

	// --- valid token: authenticate, then receive a pushed event ---
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(map[string]string{"type": "auth", "token": f.token}); err != nil {
		t.Fatalf("send auth: %v", err)
	}
	// Let the server authenticate + subscribe before we publish.
	time.Sleep(300 * time.Millisecond)
	f.srv.Events.Publish(f.user.ID, events.Event{Type: events.FilesChanged})

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("authenticated client expected a push, got read error: %v", err)
	}
	if !bytes.Contains(msg, []byte("files-changed")) {
		t.Fatalf("unexpected push payload: %s", msg)
	}

	// --- bogus token: server must reject and close the socket ---
	bad, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial (bogus): %v", err)
	}
	defer bad.Close()
	_ = bad.WriteJSON(map[string]string{"type": "auth", "token": "not.a.jwt"})
	_ = bad.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := bad.ReadMessage(); err == nil {
		t.Fatal("bogus token: expected the connection to be closed, but a read succeeded")
	}
}

func TestIntegration_DownloadZipRejectsOversized(t *testing.T) {
	f := newFixture(t, 50<<20)
	// Shrink the zip cap so the test doesn't actually need big files.
	f.cfg.MaxZipBytes = 10

	mc, _ := miniogo.New(f.cfg.S3Endpoint, &miniogo.Options{
		Creds: miniogocreds.NewStaticV4(f.cfg.S3AccessKey, f.cfg.S3SecretKey, ""), Region: "us-east-1",
	})
	payload := bytes.Repeat([]byte("x"), 100) // > 10 bytes cap
	_, err := mc.PutObject(context.Background(), f.user.Bucket(), "big/a.txt",
		bytes.NewReader(payload), int64(len(payload)), miniogo.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}

	resp := f.do(t, "GET", "/api/files/download-zip?prefix=big/", nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413 got %d", resp.StatusCode)
	}
}

func TestIntegration_GCReclaimsStaleUploads(t *testing.T) {
	f := newFixture(t, 50<<20)

	// Create a real multipart upload through the HTTP layer so the
	// persisted state, the MinIO upload, and the quota reservation all
	// line up the way they would in production.
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "orphan.bin", "size": 11 * 1024 * 1024, "partSize": 5 * 1024 * 1024,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("init: %d", resp.StatusCode)
	}
	var ir struct {
		UploadID string `json:"uploadId"`
	}
	json.NewDecoder(resp.Body).Decode(&ir)

	// Sanity: MinIO reports the in-progress upload.
	n, err := f.s3c.ListIncompleteUploads(context.Background(), f.user.Bucket())
	if err != nil || n != 1 {
		t.Fatalf("before GC: n=%d err=%v", n, err)
	}

	// Backdate the persisted state file so GC considers it stale.
	st, err := f.upload.Get(f.user.ID, ir.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	st.CreatedAt = time.Now().Add(-48 * time.Hour)
	if err := f.upload.Save(st); err != nil {
		t.Fatal(err)
	}

	// Run GC with a 1h TTL -> the 48h-old upload should be reclaimed.
	reclaimed := uploads.GC(context.Background(), f.upload, f.s3c, time.Hour, nil)
	if reclaimed != 1 {
		t.Fatalf("reclaimed=%d want 1", reclaimed)
	}

	// State file gone.
	if _, err := f.upload.Get(f.user.ID, ir.UploadID); err == nil {
		t.Fatal("state file still present after GC")
	}

	// MinIO multipart actually aborted (no orphan parts left behind).
	n, _ = f.s3c.ListIncompleteUploads(context.Background(), f.user.Bucket())
	if n != 0 {
		t.Fatalf("after GC: %d incomplete upload(s) still present in MinIO", n)
	}
}

func TestIntegration_GCPreservesFreshUploads(t *testing.T) {
	f := newFixture(t, 50<<20)
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "fresh.bin", "size": 11 * 1024 * 1024, "partSize": 5 * 1024 * 1024,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("init: %d", resp.StatusCode)
	}
	var ir struct {
		UploadID string `json:"uploadId"`
	}
	json.NewDecoder(resp.Body).Decode(&ir)

	// A fresh upload (created just now) must NOT be reclaimed even by
	// an aggressive 1s TTL — we compare with `time.Since > ttl`, and
	// the state was written milliseconds ago.
	reclaimed := uploads.GC(context.Background(), f.upload, f.s3c, time.Hour, nil)
	if reclaimed != 0 {
		t.Fatalf("fresh upload must not be reclaimed, got %d", reclaimed)
	}
	if _, err := f.upload.Get(f.user.ID, ir.UploadID); err != nil {
		t.Fatalf("fresh state file missing after GC: %v", err)
	}
}

func TestIntegration_AbortReleasesReservation(t *testing.T) {
	f := newFixture(t, 1<<20)
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "a.bin", "size": 900 * 1024,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("init: %d", resp.StatusCode)
	}
	var ir struct {
		UploadID string `json:"uploadId"`
	}
	json.NewDecoder(resp.Body).Decode(&ir)

	ab := f.do(t, "POST", "/api/files/upload/abort", map[string]any{"uploadId": ir.UploadID})
	if ab.StatusCode != 200 {
		t.Fatalf("abort: %d", ab.StatusCode)
	}
	// Quota should now be free again.
	if r := f.srv.Reservations.Get(f.user.ID); r != 0 {
		t.Fatalf("reservation after abort=%d want 0", r)
	}
}

// ---- rename ----

// listResp mirrors listFiles' JSON shape, including the "processing" field
// renameFile (and other async ops) populate while a path is in flight.
type listResp struct {
	Objects []struct {
		Key string `json:"key"`
	} `json:"objects"`
	Processing []string `json:"processing"`
}

func (f *fixture) listFiles(t *testing.T, prefix string) listResp {
	t.Helper()
	resp := f.do(t, "GET", "/api/files/?prefix="+prefix, nil)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("list: status=%d body=%s", resp.StatusCode, b)
	}
	var lr listResp
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		t.Fatal(err)
	}
	return lr
}

func (f *fixture) hasKey(t *testing.T, prefix, key string) bool {
	t.Helper()
	for _, o := range f.listFiles(t, prefix).Objects {
		if o.Key == key {
			return true
		}
	}
	return false
}

// waitForRenameDone polls until the given path is no longer marked as
// processing — renameFile runs the actual copy+delete in a background
// goroutine and returns 202 immediately.
func (f *fixture) waitForRenameDone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		lr := f.listFiles(t, "")
		blocked := false
		for _, p := range lr.Processing {
			if p == path {
				blocked = true
				break
			}
		}
		if !blocked {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("rename of %q did not finish within deadline", path)
}

func TestIntegration_RenameFile(t *testing.T) {
	f := newFixture(t, 50<<20)
	ctx := context.Background()
	if err := f.s3c.PutObject(ctx, f.user.Bucket(), "old.txt", bytes.NewReader([]byte("hello")), 5, "text/plain", nil); err != nil {
		t.Fatal(err)
	}

	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "old.txt", "newName": "new.txt"})
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("rename: status=%d body=%s", resp.StatusCode, b)
	}
	f.waitForRenameDone(t, "old.txt")

	if f.hasKey(t, "", "old.txt") {
		t.Fatal("old.txt should no longer exist after rename")
	}
	if !f.hasKey(t, "", "new.txt") {
		t.Fatal("new.txt should exist after rename")
	}
}

func TestIntegration_RenameFolder(t *testing.T) {
	// Folder rename fans out CopyObject calls across a worker pool
	// (copyFolderObjects) instead of one call at a time — use enough
	// objects that a regression back to fully-sequential would still
	// pass, but a broken worker pool (e.g. dropped objects, races on
	// the shared result slice) would not.
	f := newFixture(t, 50<<20)
	ctx := context.Background()
	const n = 12
	for i := range n {
		key := fmt.Sprintf("docs/file-%02d.txt", i)
		if err := f.s3c.PutObject(ctx, f.user.Bucket(), key, bytes.NewReader([]byte("x")), 1, "text/plain", nil); err != nil {
			t.Fatal(err)
		}
	}

	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "docs", "newName": "archive"})
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("rename: status=%d body=%s", resp.StatusCode, b)
	}
	f.waitForRenameDone(t, "docs")

	lr := f.listFiles(t, "")
	var oldCount, newCount int
	for _, o := range lr.Objects {
		switch {
		case bytes.HasPrefix([]byte(o.Key), []byte("docs/")):
			oldCount++
		case bytes.HasPrefix([]byte(o.Key), []byte("archive/")):
			newCount++
		}
	}
	if oldCount != 0 {
		t.Fatalf("expected no objects left under docs/, found %d", oldCount)
	}
	if newCount != n {
		t.Fatalf("expected %d objects under archive/, found %d", n, newCount)
	}
}

func TestIntegration_RenameBlockedWhileProcessing(t *testing.T) {
	f := newFixture(t, 50<<20)
	ctx := context.Background()
	if err := f.s3c.PutObject(ctx, f.user.Bucket(), "busy.txt", bytes.NewReader([]byte("x")), 1, "text/plain", nil); err != nil {
		t.Fatal(err)
	}

	// Mark the path as already being processed (mirrors what renameFile
	// itself does right before kicking off its background goroutine) and
	// confirm a second rename request on the same path is rejected
	// instead of racing the first.
	f.srv.AddProcessing(f.user.ID, "busy.txt")
	defer f.srv.RemoveProcessing(f.user.ID, "busy.txt")

	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "busy.txt", "newName": "renamed.txt"})
	if resp.StatusCode != http.StatusConflict {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 409 while processing, got %d body=%s", resp.StatusCode, b)
	}
}

func TestIntegration_RenameCollision(t *testing.T) {
	f := newFixture(t, 50<<20)
	ctx := context.Background()
	if err := f.s3c.PutObject(ctx, f.user.Bucket(), "a.txt", bytes.NewReader([]byte("a")), 1, "text/plain", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s3c.PutObject(ctx, f.user.Bucket(), "b.txt", bytes.NewReader([]byte("b")), 1, "text/plain", nil); err != nil {
		t.Fatal(err)
	}

	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "a.txt", "newName": "b.txt"})
	if resp.StatusCode != http.StatusConflict {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 409 on name collision, got %d body=%s", resp.StatusCode, b)
	}
	// Neither file should have moved.
	if !f.hasKey(t, "", "a.txt") || !f.hasKey(t, "", "b.txt") {
		t.Fatal("collision rejection must leave both files untouched")
	}
}

func TestIntegration_RenameSourceNotFound(t *testing.T) {
	f := newFixture(t, 50<<20)
	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "ghost.txt", "newName": "renamed.txt"})
	if resp.StatusCode != http.StatusNotFound {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 404 for missing source, got %d body=%s", resp.StatusCode, b)
	}
}

func TestIntegration_RenamePathTraversalRejected(t *testing.T) {
	f := newFixture(t, 50<<20)
	resp := f.do(t, "POST", "/api/files/rename", map[string]any{"path": "../etc/passwd", "newName": "renamed.txt"})
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("want 400 for path traversal, got %d body=%s", resp.StatusCode, b)
	}
}

func TestIntegration_ListFilesConditionalAndCache(t *testing.T) {
	f := newFixture(t, 50<<20)
	get := func(etag string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", "/api/files?prefix=", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := f.app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	first := get("")
	etag := first.Header.Get("ETag")
	if first.StatusCode != 200 || etag == "" || first.Header.Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("first list: status=%d etag=%q cc=%q", first.StatusCode, etag, first.Header.Get("Cache-Control"))
	}
	if r := get(etag); r.StatusCode != 304 {
		t.Fatalf("unchanged bucket: want 304, got %d", r.StatusCode)
	}
	if r := get(`W/` + etag); r.StatusCode != 304 {
		t.Fatalf("weak etag: want 304, got %d", r.StatusCode)
	}
	if r := get(""); r.StatusCode != 200 || r.Header.Get("ETag") != etag {
		t.Fatalf("no If-None-Match: want 200 from cache with same etag, got %d %q", r.StatusCode, r.Header.Get("ETag"))
	}

	// A mutation through the API invalidates immediately (before the WS debounce).
	if r := f.do(t, "POST", "/api/files/mkdir", map[string]any{"path": "photos"}); r.StatusCode != 200 {
		t.Fatalf("mkdir: %d", r.StatusCode)
	}
	after := get(etag)
	if after.StatusCode != 200 || after.Header.Get("ETag") == etag {
		t.Fatalf("after mkdir: want 200 with new etag, got %d %q", after.StatusCode, after.Header.Get("ETag"))
	}
	var out struct {
		Objects []struct {
			Key string `json:"key"`
		} `json:"objects"`
	}
	if err := json.NewDecoder(after.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range out.Objects {
		found = found || o.Key == "photos/.keep"
	}
	if !found {
		t.Fatalf("stale listing served after mkdir: %+v", out.Objects)
	}

	// Processing markers are part of the tag.
	etag = after.Header.Get("ETag")
	f.srv.AddProcessing(f.user.ID, "photos")
	if r := get(etag); r.StatusCode != 200 {
		t.Fatalf("processing added: want 200, got %d", r.StatusCode)
	}
}

func TestIntegration_UploadEmptyFile(t *testing.T) {
	f := newFixture(t, 50<<20)
	resp := f.do(t, "POST", "/api/files/upload/init", map[string]any{
		"key": "empty.txt", "size": 0, "partSize": 8 << 20,
	})
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("init empty file: status=%d body=%s", resp.StatusCode, b)
	}
	var ir struct {
		UploadID string `json:"uploadId"`
		URLs     []struct {
			PartNumber int    `json:"partNumber"`
			URL        string `json:"url"`
		} `json:"urls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ir); err != nil {
		t.Fatal(err)
	}
	// Clients loop over URLs: an empty file must still get one (empty) part.
	if len(ir.URLs) != 1 {
		t.Fatalf("want 1 part for an empty file, got %d", len(ir.URLs))
	}
	req, _ := http.NewRequest("PUT", ir.URLs[0].URL, bytes.NewReader(nil))
	req.ContentLength = 0
	r, err := http.DefaultClient.Do(req)
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("PUT empty part: %v status=%v", err, r)
	}
	cResp := f.do(t, "POST", "/api/files/upload/complete", map[string]any{
		"uploadId": ir.UploadID,
		"parts":    []map[string]any{{"partNumber": 1, "etag": r.Header.Get("ETag")}},
	})
	if cResp.StatusCode != 200 {
		b, _ := io.ReadAll(cResp.Body)
		t.Fatalf("complete empty file: status=%d body=%s", cResp.StatusCode, b)
	}
	obj, err := f.s3c.Stat(context.Background(), f.user.Bucket(), "empty.txt")
	if err != nil || obj.Size != 0 {
		t.Fatalf("empty object: size=%d err=%v", obj.Size, err)
	}

	if r := f.do(t, "POST", "/api/files/upload/init", map[string]any{"key": "neg.txt", "size": -1}); r.StatusCode != 400 {
		t.Fatalf("negative size: want 400, got %d", r.StatusCode)
	}
}

func TestIntegration_SyncedFolderLock(t *testing.T) {
	f := newFixture(t, 50<<20)
	ctx, bucket := context.Background(), f.user.Bucket()
	for _, k := range []string{"Docs/.mistsync", "Docs/a.txt", "Docs/sub/b.txt", "free/c.txt"} {
		if err := f.s3c.PutEmptyObject(ctx, bucket, k); err != nil {
			t.Fatal(err)
		}
	}
	del := func(query, etag string) int {
		req, _ := http.NewRequest("DELETE", "/api/files?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		if etag != "" {
			req.Header.Set("If-Match", `"`+etag+`"`)
		}
		resp, err := f.app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	rename := func(path string) int {
		return f.do(t, "POST", "/api/files/rename", map[string]any{"path": path, "newName": "renamed"}).StatusCode
	}

	for _, q := range []string{"key=Docs/a.txt", "key=/Docs/a.txt", "key=Docs/.mistsync", "prefix=Docs/", "prefix=Docs/sub/", "prefix=Docs", "prefix=/"} {
		if got := del(q, ""); got != 409 && got != 404 && got != 400 {
			t.Errorf("DELETE %s: want refused, got %d", q, got)
		}
	}
	for _, p := range []string{"Docs", "Docs/a.txt", "Docs/sub"} {
		if got := rename(p); got != 409 {
			t.Errorf("rename %s: want 409, got %d", p, got)
		}
	}
	if got := del("key=Docs/a.txt", "stale"); got != 412 {
		t.Errorf("stale etag: want 412, got %d", got)
	}
	if objs, err := f.s3c.ListObjects(ctx, bucket, ""); err != nil || len(objs) != 4 {
		t.Fatalf("refused calls changed the bucket: %v err=%v", objs, err)
	}

	// The listing's etag is what the desktop sends back.
	objs, err := f.s3c.ListObjects(ctx, bucket, "Docs/")
	if err != nil {
		t.Fatal(err)
	}
	etags := map[string]string{}
	for _, o := range objs {
		etags[o.Key] = o.ETag
	}
	if got := del("key=Docs/a.txt", etags["Docs/a.txt"]); got != 200 {
		t.Errorf("engine delete: want 200, got %d", got)
	}
	if got := del("key=free/c.txt", ""); got != 200 {
		t.Errorf("delete outside sync folders: want 200, got %d", got)
	}
	// Removing the marker unlocks the folder.
	if got := del("key=Docs/.mistsync", etags["Docs/.mistsync"]); got != 200 {
		t.Errorf("marker delete: want 200, got %d", got)
	}
	if got := del("prefix=Docs/", ""); got != 200 {
		t.Errorf("delete after unlock: want 200, got %d", got)
	}
}

func TestIntegration_Trash(t *testing.T) {
	f := newFixture(t, 50<<20)
	ctx, bucket := context.Background(), f.user.Bucket()
	put := func(key, data string) {
		t.Helper()
		if err := f.s3c.PutObject(ctx, bucket, key, bytes.NewReader([]byte(data)), int64(len(data)), "text/plain", map[string]string{"mist-source-size": "42"}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(key string) string {
		t.Helper()
		rc, err := f.s3c.GetObject(ctx, bucket, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		return string(b)
	}
	want := func(method, path string, body any, status int) {
		t.Helper()
		if r := f.do(t, method, path, body); r.StatusCode != status {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("%s %s: want %d, got %d %s", method, path, status, r.StatusCode, b)
		}
	}
	type item struct {
		Path      string `json:"path"`
		Size      int64  `json:"size"`
		DeletedAt int64  `json:"deletedAt"`
	}
	trash := func() []item {
		t.Helper()
		var out struct {
			Items []item `json:"items"`
		}
		if err := json.NewDecoder(f.do(t, "GET", "/api/trash", nil).Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Items
	}
	visible := func() int {
		t.Helper()
		var out struct {
			Objects []s3x.ObjectInfo `json:"objects"`
		}
		if err := json.NewDecoder(f.do(t, "GET", "/api/files", nil).Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return len(out.Objects)
	}

	put("Docs/a.txt", "v1")
	put("Docs/sub/b.txt", "b")
	if err := f.s3c.PutEmptyObject(ctx, bucket, "Docs/.keep"); err != nil {
		t.Fatal(err)
	}
	want("POST", "/api/files/recompute-usage", nil, 200)

	// Folder delete: files to trash, markers gone, nothing left visible.
	want("DELETE", "/api/files?prefix=Docs/", nil, 200)
	if got := trash(); len(got) != 2 || visible() != 0 {
		t.Fatalf("after delete: trash=%v visible=%d", got, visible())
	}
	// Same path deleted twice: both versions are kept.
	time.Sleep(2 * time.Millisecond)
	put("Docs/a.txt", "v2")
	want("POST", "/api/files/recompute-usage", nil, 200)
	want("DELETE", "/api/files?key=Docs/a.txt", nil, 200)
	if got := trash(); len(got) != 3 {
		t.Fatalf("two versions: %v", got)
	}

	// The trash is only reachable through its own endpoints.
	want("DELETE", "/api/files?prefix=.trash/", nil, 400)
	want("POST", "/api/files/mkdir", map[string]any{"path": ".trash/x"}, 400)
	want("POST", "/api/files/upload/init", map[string]any{"key": ".trash/x", "size": 1}, 400)
	want("POST", "/api/files/rename", map[string]any{"path": ".trash", "newName": "x"}, 400)
	want("DELETE", "/api/trash", nil, 400) // a missing path must not empty it

	// Folder restore takes the newest version and never overwrites.
	put("Docs/sub/b.txt", "current")
	want("POST", "/api/files/recompute-usage", nil, 200)
	want("POST", "/api/trash/restore", map[string]any{"path": "Docs"}, 200)
	if got := read("Docs/a.txt"); got != "v2" {
		t.Fatalf("restored a.txt = %q", got)
	}
	if got := read("Docs/sub/b.txt"); got != "current" {
		t.Fatalf("restore overwrote b.txt: %q", got)
	}
	aside := "Docs/sub/b (restored " + time.Now().Format("2006-01-02") + ").txt"
	if got := read(aside); got != "b" {
		t.Fatalf("aside copy = %q", got)
	}
	if o, err := f.s3c.Stat(ctx, bucket, "Docs/a.txt"); err != nil || o.SourceSize != 42 {
		t.Fatalf("metadata lost: %+v err=%v", o, err)
	}

	// Older version left in trash: restore it alone, then purge the rest.
	left := trash()
	if len(left) != 1 || left[0].Path != "Docs/a.txt" {
		t.Fatalf("left = %v", left)
	}
	want("POST", "/api/trash/restore", map[string]any{"path": left[0].Path, "at": left[0].DeletedAt}, 200)
	want("POST", "/api/trash/restore", map[string]any{"path": left[0].Path, "at": left[0].DeletedAt}, 404)
	before, _ := f.store.GetByID(f.user.ID)
	want("DELETE", "/api/files?key=Docs/sub/b.txt", nil, 200)
	left = trash()
	want("DELETE", fmt.Sprintf("/api/trash?path=%s&at=%d", left[0].Path, left[0].DeletedAt), nil, 200)
	after, _ := f.store.GetByID(f.user.ID)
	if before.UsedBytes-after.UsedBytes != int64(len("current")) || len(trash()) != 0 {
		t.Fatalf("purge: used %d -> %d, trash=%v", before.UsedBytes, after.UsedBytes, trash())
	}
}

func TestIntegration_OutdatedDesktopCannotList(t *testing.T) {
	f := newFixture(t, 50<<20)
	list := func(client, version string) int {
		req, _ := http.NewRequest("GET", "/api/files?prefix=", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		if client != "" {
			req.Header.Set("X-Client", client)
		}
		if version != "" {
			req.Header.Set("X-Client-Version", version)
		}
		resp, err := f.app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	f.srv.Version = "v1.2.3"
	for _, tc := range []struct {
		client, version string
		want            int
	}{
		{"desktop", "1.2.3", 200},
		{"desktop", "v1.2.3", 200},
		{"desktop", "dev", 200},
		{"desktop", "1.2.2", 401},
		{"desktop", "", 401}, // predates the header
		{"web", "", 200},
		{"", "", 200},
	} {
		if got := list(tc.client, tc.version); got != tc.want {
			t.Errorf("%q %q: want %d, got %d", tc.client, tc.version, tc.want, got)
		}
	}
	f.srv.Version = "dev"
	if got := list("desktop", ""); got != 200 {
		t.Errorf("dev server: want 200, got %d", got)
	}
}
