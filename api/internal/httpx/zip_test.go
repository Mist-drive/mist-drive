package httpx

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/yann/mist-drive/api/internal/config"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/users"
)

// zipOver serves streamZip on a real listener over a fake S3 holding a.txt
// and b.txt, and returns what the client got. b.txt is cut when broken.
func zipOver(t *testing.T, broken bool) ([]byte, error) {
	t.Helper()
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`+
				`<Contents><Key>d/a.txt</Key><Size>5</Size></Contents>`+
				`<Contents><Key>d/b.txt</Key><Size>5</Size></Contents></ListBucketResult>`)
			return
		}
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("ETag", `"e"`)
		if broken && strings.HasSuffix(r.URL.Path, "b.txt") {
			w.WriteHeader(http.StatusForbidden) // not retried by the S3 client
			return
		}
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte("hello"))
	}))
	defer s3.Close()
	host := strings.TrimPrefix(s3.URL, "http://")
	s3c, err := s3x.New(host, "key", "secret", false, host)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Cfg: &config.Config{}, S3: s3c}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Get("/zip", func(c *fiber.Ctx) error { return srv.streamZip(c, &users.User{ID: "user-1"}, "d/") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	defer ln.Close() // not app.Shutdown: fasthttp races there with request contexts

	res, err := http.Get("http://" + ln.Addr().String() + "/zip")
	if err != nil {
		return nil, err // cut before the headers were flushed
	}
	defer res.Body.Close()
	return io.ReadAll(res.Body)
}

func TestStreamZipComplete(t *testing.T) {
	b, err := zipOver(t, false)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("bad zip: %v", err)
	}
}

// Storage failing midway must fail the download, not end it cleanly.
func TestStreamZipFailureCutsConnection(t *testing.T) {
	b, err := zipOver(t, true)
	if err == nil {
		t.Fatal("client saw a clean end of stream")
	}
	if _, zerr := zip.NewReader(bytes.NewReader(b), int64(len(b))); zerr == nil {
		t.Fatal("incomplete zip looks valid")
	}
}
