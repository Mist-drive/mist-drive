// Package apiclient is the desktop app's thin wrapper around the
// mist-drive HTTP API. It mirrors the endpoints the web UI uses, but
// lives on the Go side so the sync engine (which has no DOM) can share
// the same call paths as the UI.
package apiclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

type Client struct {
	baseURL string
	version string
	// mu guards token and refreshCookie: the sync engine calls in from
	// several goroutines. refreshMu single-flights refresh.
	mu            sync.Mutex
	refreshMu     sync.Mutex
	token         string
	refreshCookie string                            // mist_rt value, "" = no refresh session
	onRefresh     func(token, refreshCookie string) // persists rotated tokens
	http          *http.Client
	slowHTTP      *http.Client // no time-to-first-byte cap, see deleteTimeout
	// Optional outbound byte-rate limiter applied to every multipart
	// part PUT. Shared across all concurrent parts so the total throughput
	// across the process stays under the cap. nil = unlimited.
	uploadLimiter *rate.Limiter
	deviceCookie  string // trusted-device cookie value (mist_device)
	// listMu guards the last /api/files response, replayed on 304.
	listMu   sync.Mutex
	listETag string
	lastList ListResponse
}

func (c *Client) SetDeviceCookie(cookie string) { c.deviceCookie = cookie }

// SetRefresh enables transparent refresh on 401. onRefresh receives the
// new access token and the (possibly rotated) refresh cookie to persist.
func (c *Client) SetRefresh(refreshCookie string, onRefresh func(token, refreshCookie string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshCookie = refreshCookie
	c.onRefresh = onRefresh
}

// Token returns the current access token.
func (c *Client) Token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// SetUploadRateKBps installs / replaces the shared upload rate limiter.
// Pass 0 to disable (unlimited).
func (c *Client) SetUploadRateKBps(kbps int) {
	if kbps <= 0 {
		c.uploadLimiter = nil
		return
	}
	bps := rate.Limit(kbps * 1024)
	// Burst = 1s of bytes; small enough to throttle quickly, large
	// enough that we don't spend all our time waiting on tiny allocs.
	c.uploadLimiter = rate.NewLimiter(bps, kbps*1024)
}

// limitedReader applies a byte-rate limiter to an io.Reader. Used to
// throttle multipart part uploads across all in-flight PUTs.
type limitedReader struct {
	r   io.Reader
	lim *rate.Limiter
}

func (lr *limitedReader) Read(p []byte) (int, error) {
	n, err := lr.r.Read(p)
	if n > 0 && lr.lim != nil {
		// WaitN blocks until n tokens are available. Context.Background
		// is fine — we never expect the limiter to be cancelled and the
		// http.Client Timeout will bound wall-clock time anyway.
		_ = lr.lim.WaitN(context.Background(), n)
	}
	return n, err
}

// ProgressFunc reports upload progress. Called concurrently from part
// goroutines; implementations must be safe for concurrent use.
type ProgressFunc func(loaded, total int64)

// progressReader counts bytes read into a shared atomic slot and fires
// a throttled aggregator so concurrent parts collapse into one callback
// no more than once per ~80ms.
type progressReader struct {
	r    io.Reader
	slot *atomic.Int64 // per-part bytes transferred
	fn   func()        // throttled aggregator
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.slot.Add(int64(n))
		pr.fn()
	}
	return n, err
}

type PublicUser struct {
	ID         string `json:"id"`
	Login      string `json:"login"`
	Role       string `json:"role"`
	QuotaBytes int64  `json:"quotaBytes"`
	UsedBytes  int64  `json:"usedBytes"`
}

type Features struct {
	SSO      bool `json:"sso"`
	AuditLog bool `json:"auditLog"`
}

type HealthResponse struct {
	OK       bool     `json:"ok"`
	Version  string   `json:"version"`
	Features Features `json:"features"`
}

func (c *Client) Health() (HealthResponse, error) {
	var r HealthResponse
	if err := c.do("GET", "/health", nil, &r); err != nil {
		return HealthResponse{}, err
	}
	return r, nil
}

type loginReq struct {
	Login          string `json:"login"`
	Password       string `json:"password"`
	ClientVersion  string `json:"clientVersion,omitempty"`
	TotpCode       string `json:"totpCode,omitempty"`
	RememberDevice bool   `json:"rememberDevice,omitempty"`
	Refresh        bool   `json:"refresh,omitempty"`
}

// LoginResult is the union returned by Login.
// When TotpRequired is true, the other fields are zero — caller must re-call with a code.
type LoginResult struct {
	TotpRequired  bool       `json:"totp_required,omitempty"`
	Token         string     `json:"token,omitempty"`
	User          PublicUser `json:"user"`
	DeviceCookie  string     `json:"-"` // extracted from Set-Cookie, not in body
	RefreshCookie string     `json:"-"` // mist_rt, extracted from Set-Cookie
}

// callTimeout bounds short JSON calls (and time-to-first-byte on every
// call). Streaming calls get no wall-clock cap. var, not const, so tests
// can shrink it.
var callTimeout = 30 * time.Second

// deleteTimeout bounds If-Match deletes: the server answers only once the
// file is fully copied to the trash, which takes minutes for a huge one.
const deleteTimeout = 30 * time.Minute

// New builds a client against the given base URL. Certificates are
// verified except on loopback hosts (local self-signed dev certs).
func New(baseURL, token, version string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()                        //nolint:forcetypeassert // stdlib guarantees *http.Transport
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: IsLoopbackURL(baseURL)} //nolint:gosec // G402: loopback only (local self-signed dev certs)
	// Bounds time-to-first-byte only, never the body: a dead server is
	// still caught, a long transfer is not.
	slow := tr.Clone()
	tr.ResponseHeaderTimeout = callTimeout
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		version: version,
		// No http.Client.Timeout: it also bounds body streaming, so a
		// folder zip or a rate-limited part upload taking longer than it
		// died mid-transfer. Short JSON calls carry their own deadline.
		// ponytail: a body that stalls after headers hangs forever, add a
		// read-idle watchdog if that ever shows up.
		http:     &http.Client{Transport: tr},
		slowHTTP: &http.Client{Transport: slow},
	}
}

// IsLoopbackURL reports whether rawURL targets this machine (localhost,
// *.localhost or a loopback IP), the only case where skipping TLS
// verification can't be abused by a network attacker.
func IsLoopbackURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Client) SetToken(t string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = t
}

// send runs an authenticated request made by build (called again for
// the retry, so bodies must be rebuildable). On 401 it refreshes the
// session once and retries.
func (c *Client) send(build func() (*http.Request, error)) (*http.Response, error) {
	return c.sendVia(c.http, build)
}

func (c *Client) sendVia(hc *http.Client, build func() (*http.Request, error)) (*http.Response, error) {
	res, tok, err := c.sendOnce(hc, build)
	if err != nil || res.StatusCode != http.StatusUnauthorized || isOutdated(res) || !c.refresh(tok) {
		return res, err
	}
	res.Body.Close()
	res, _, err = c.sendOnce(hc, build)
	return res, err
}

// isOutdated reports whether a 401 means "update the app": a new token can't
// fix that. The body is put back for the caller to read.
func isOutdated(res *http.Response) bool {
	b, _ := io.ReadAll(res.Body) // on error the prefix check just fails
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(b))
	return bytes.HasPrefix(b, []byte("client outdated"))
}

func (c *Client) sendOnce(hc *http.Client, build func() (*http.Request, error)) (*http.Response, string, error) {
	req, err := build()
	if err != nil {
		return nil, "", fmt.Errorf("build request: %w", err)
	}
	tok := c.Token()
	req.Header.Set("X-Client", "desktop")
	req.Header.Set("X-Client-Version", c.version) // checked by /api/files
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := hc.Do(req)
	return res, tok, err
}

// refresh trades the refresh cookie for a new access token. stale is the
// token that got the 401: if another goroutine already replaced it, the
// caller just retries with the new one.
func (c *Client) refresh(stale string) bool {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.Lock()
	tok, cookie := c.token, c.refreshCookie
	c.mu.Unlock()
	if tok != stale {
		return true
	}
	if cookie == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/auth/refresh", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Client", "desktop")
	req.Header.Set("User-Agent", "Mist Drive Desktop/"+c.version)
	req.AddCookie(&http.Cookie{Name: "mist_rt", Value: cookie}) //nolint:gosec // G124: outgoing request cookie, attributes don't apply
	res, err := c.http.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusUnauthorized {
			// Session is dead server-side, stop retrying until next login.
			c.mu.Lock()
			c.refreshCookie = ""
			c.mu.Unlock()
		}
		return false
	}
	var r LoginResult
	if json.NewDecoder(res.Body).Decode(&r) != nil || r.Token == "" {
		return false
	}
	// No Set-Cookie means the grace path: keep the current cookie.
	for _, ck := range res.Cookies() {
		if ck.Name == "mist_rt" && ck.Value != "" {
			cookie = ck.Value
		}
	}
	c.mu.Lock()
	c.token, c.refreshCookie = r.Token, cookie
	cb := c.onRefresh
	c.mu.Unlock()
	if cb != nil {
		cb(r.Token, cookie)
	}
	return true
}

func (c *Client) do(method, path string, body any, out any) error {
	return c.doVia(c.http, callTimeout, method, path, "", body, out)
}

// doVia is do with an explicit client and deadline, and an optional If-Match
// precondition (bare etag).
func (c *Client) doVia(hc *http.Client, timeout time.Duration, method, path, etag string, body any, out any) error {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return fmt.Errorf("encode request body: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := c.sendVia(hc, func() (*http.Request, error) {
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.deviceCookie != "" {
			req.Header.Set("Cookie", "mist_device="+c.deviceCookie)
		}
		if etag != "" {
			req.Header.Set("If-Match", `"`+etag+`"`)
		}
		return req, nil
	})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			return fmt.Errorf("decode %s %s response: %w", method, path, err)
		}
	}
	return nil
}

// Login exchanges credentials for a JWT. Pass empty totpCode on first attempt;
// if TotpRequired is true in the response, call again with the user's code.
// rememberDevice=true causes the server to set a 30-day trusted-device cookie.
func (c *Client) Login(login, password, totpCode string, rememberDevice bool) (LoginResult, error) {
	body, err := json.Marshal(loginReq{
		Login: login, Password: password,
		ClientVersion:  c.version,
		TotpCode:       totpCode,
		RememberDevice: rememberDevice,
		Refresh:        true,
	})
	if err != nil {
		return LoginResult{}, fmt.Errorf("encode login request: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/auth/login", bytes.NewReader(body))
	if err != nil {
		return LoginResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client", "desktop")
	req.Header.Set("User-Agent", "Mist Drive Desktop/"+c.version)
	if c.deviceCookie != "" {
		req.Header.Set("Cookie", "mist_device="+c.deviceCookie)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return LoginResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(res.Body)
		return LoginResult{}, fmt.Errorf("%d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	var r LoginResult
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		return LoginResult{}, fmt.Errorf("decode login response: %w", err)
	}
	if r.TotpRequired {
		return r, nil
	}
	c.SetToken(r.Token)
	for _, ck := range res.Cookies() {
		switch ck.Name {
		case "mist_device":
			r.DeviceCookie = ck.Value
		case "mist_rt":
			r.RefreshCookie = ck.Value
		}
	}
	return r, nil
}

// Logout drops the server-side refresh session. Best effort: a dead
// server just leaves the session to expire.
func (c *Client) Logout() {
	c.mu.Lock()
	cookie := c.refreshCookie
	c.refreshCookie = ""
	c.mu.Unlock()
	if cookie == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/auth/logout", nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Client", "desktop")
	req.AddCookie(&http.Cookie{Name: "mist_rt", Value: cookie}) //nolint:gosec // G124: outgoing request cookie, attributes don't apply
	if res, err := c.http.Do(req); err == nil {
		res.Body.Close()
	}
}

// Me returns the currently authenticated user. Used to verify a
// restored token on startup and to keep quota info fresh in the UI.
func (c *Client) Me() (PublicUser, error) {
	if c.Token() == "" {
		return PublicUser{}, errors.New("not authenticated")
	}
	var u PublicUser
	if err := c.do("GET", "/api/me", nil, &u); err != nil {
		return PublicUser{}, err
	}
	return u, nil
}

// --- files ---

type ObjectInfo struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	ETag         string `json:"etag"`
	LastModified string `json:"lastModified"`
	SourceSize   int64  `json:"sourceSize,omitempty"`
}

type ListResponse struct {
	Objects    []ObjectInfo `json:"objects"`
	Processing []string     `json:"processing"`
}

// ListFiles returns the whole bucket listing. It revalidates with
// If-None-Match (like a browser cache): an unchanged bucket costs a
// body-less 304 and replays the last response. The returned slices are
// shared with that cache, callers must not modify them.
func (c *Client) ListFiles() (ListResponse, error) {
	c.listMu.Lock()
	etag, cached := c.listETag, c.lastList
	c.listMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	res, err := c.send(func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+"/api/files?prefix=", nil)
		if err != nil {
			return nil, err
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		return req, nil
	})
	if err != nil {
		return ListResponse{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified && etag != "" {
		return cached, nil
	}
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(res.Body)
		return ListResponse{}, fmt.Errorf("%d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out ListResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return ListResponse{}, fmt.Errorf("decode file list: %w", err)
	}
	c.listMu.Lock()
	c.listETag, c.lastList = res.Header.Get("ETag"), out
	c.listMu.Unlock()
	return out, nil
}

func (c *Client) Rename(path, newName string) error {
	return c.do("POST", "/api/files/rename", map[string]string{"path": path, "newName": newName}, nil)
}

func (c *Client) DeleteFile(key string) error {
	return c.do("DELETE", "/api/files?key="+urlEscape(key), nil, nil)
}

// DeleteFileIfMatch deletes key only if it is still the version named by etag.
// The server requires it inside synced folders.
func (c *Client) DeleteFileIfMatch(key, etag string) error {
	return c.doVia(c.slowHTTP, deleteTimeout, "DELETE", "/api/files?key="+urlEscape(key), etag, nil, nil)
}

// TrashItem is a deleted file. Path is where it came from; Path + DeletedAt
// identify it (the same path can be deleted several times).
type TrashItem struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	DeletedAt int64  `json:"deletedAt"` // unix ms
}

type TrashResponse struct {
	Items      []TrashItem `json:"items"`
	Processing []string    `json:"processing"`
}

func (c *Client) ListTrash() (TrashResponse, error) {
	var r TrashResponse
	err := c.do("GET", "/api/trash", nil, &r)
	return r, err
}

// RestoreTrash restores one item (at > 0) or a folder (at == 0).
func (c *Client) RestoreTrash(path string, at int64) error {
	return c.do("POST", "/api/trash/restore", map[string]any{"path": path, "at": at}, nil)
}

// PurgeTrash permanently deletes one item (at > 0) or a folder (at == 0).
func (c *Client) PurgeTrash(path string, at int64) error {
	q := "/api/trash?path=" + urlEscape(path)
	if at > 0 {
		q += fmt.Sprintf("&at=%d", at)
	}
	return c.do("DELETE", q, nil, nil)
}

func (c *Client) EmptyTrash() error {
	return c.do("DELETE", "/api/trash?all=true", nil, nil)
}

func (c *Client) CreateFolder(path string) error {
	return c.do("POST", "/api/files/mkdir", map[string]string{"path": path}, nil)
}

func (c *Client) DeleteFolder(prefix string) error {
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return c.do("DELETE", "/api/files?prefix="+urlEscape(prefix), nil, nil)
}

// DownloadFile resolves the presigned GET URL from the API and streams
// the object to destPath. We deliberately don't buffer the body in
// memory — big files should flow straight to disk.
func (c *Client) DownloadFile(key, destPath string) error {
	var r struct {
		URL string `json:"url"`
	}
	if err := c.do("GET", "/api/files/download?key="+urlEscape(key), nil, &r); err != nil {
		return err
	}
	req, err := http.NewRequest("GET", r.URL, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return fmt.Errorf("s3 get %d", res.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	// Write aside then rename: readers (e.g. an open KeePass DB) never see a
	// half-written file. Suffix is skipped by the sync scanner.
	tmp := destPath + ".mistpart"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: %w", key, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	return os.Rename(tmp, destPath)
}

// DownloadFolder streams the API's zip endpoint for `prefix` directly
// to `destPath`. The server builds the archive on the fly so we just
// pipe the body to disk — no memory ceiling and no temp files.
func (c *Client) DownloadFolder(prefix, destPath string) error {
	res, err := c.send(func() (*http.Request, error) {
		return http.NewRequest("GET", c.baseURL+"/api/files/download-zip?prefix="+urlEscape(prefix), nil)
	})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		b, _ := io.ReadAll(res.Body)
		return fmt.Errorf("download-zip %d: %s", res.StatusCode, string(b))
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, res.Body); err != nil {
		return fmt.Errorf("download folder %s: %w", prefix, err)
	}
	return nil
}

// PreviewResult is returned by PreviewFile. Type is "image", "text", or "binary".
// Content holds a data-URI (image) or plain text; empty for binary.
type PreviewResult struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

// PreviewFile fetches a preview of key from the API. Images are returned
// as data-URIs (base64 JPEG); text as a plain string; binary as an empty
// Content field with Type "binary".
func (c *Client) PreviewFile(key string) (PreviewResult, error) {
	res, err := c.send(func() (*http.Request, error) {
		return http.NewRequest("GET", c.baseURL+"/api/files/preview?key="+url.QueryEscape(key), nil)
	})
	if err != nil {
		return PreviewResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(res.Body)
		return PreviewResult{}, fmt.Errorf("%d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	ptype := res.Header.Get("X-Preview-Type")
	if ptype == "" {
		ptype = "binary"
	}
	switch ptype {
	case "image":
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return PreviewResult{}, fmt.Errorf("read image preview: %w", err)
		}
		return PreviewResult{Type: "image", Content: "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)}, nil
	case "text":
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return PreviewResult{}, fmt.Errorf("read text preview: %w", err)
		}
		return PreviewResult{Type: "text", Content: string(data)}, nil
	default:
		return PreviewResult{Type: "binary"}, nil
	}
}

// RecomputeUsage asks the API to rescan the user's bucket and rewrite
// usedBytes from authoritative S3 listings — same endpoint the web UI
// "recompute usage" link hits. Returns the new used-bytes total.
func (c *Client) RecomputeUsage() (int64, error) {
	var r struct {
		OK        bool  `json:"ok"`
		UsedBytes int64 `json:"usedBytes"`
		Count     int   `json:"count"`
	}
	if err := c.do("POST", "/api/files/recompute-usage", nil, &r); err != nil {
		return 0, err
	}
	return r.UsedBytes, nil
}

// --- multipart upload ---

const uploadPartSize = 8 * 1024 * 1024 // matches web uploader

type partURL struct {
	PartNumber int    `json:"partNumber"`
	URL        string `json:"url"`
}
type initUploadReq struct {
	Key      string `json:"key"`
	Size     int64  `json:"size"`
	PartSize int64  `json:"partSize"`
}
type initUploadResp struct {
	UploadID string    `json:"uploadId"`
	PartSize int64     `json:"partSize"`
	URLs     []partURL `json:"urls"`
}
type completedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}
type completeReq struct {
	UploadID string          `json:"uploadId"`
	Parts    []completedPart `json:"parts"`
}

// UploadFile runs the full init / parallel PUT / complete flow for one
// local file. It satisfies the sync.API interface (no progress callback).
func (c *Client) UploadFile(localPath, remoteKey string, maxConcurrentParts int) error {
	return c.UploadFileWithProgress(context.Background(), localPath, remoteKey, maxConcurrentParts, nil)
}

// UploadFileWithProgress is the same as UploadFile but accepts a context
// for cancellation and an optional progress callback.
// onProgress may be nil. It is called from concurrent goroutines and
// is throttled to at most once per ~80ms to avoid event flooding.
func (c *Client) UploadFileWithProgress(ctx context.Context, localPath, remoteKey string, maxConcurrentParts int, onProgress ProgressFunc) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()

	var initResp initUploadResp
	if err := c.do("POST", "/api/files/upload/init", initUploadReq{
		Key: remoteKey, Size: size, PartSize: uploadPartSize,
	}, &initResp); err != nil {
		return err
	}

	// Per-part atomic counters for progress aggregation.
	slots := make([]atomic.Int64, len(initResp.URLs))
	var throttleMu sync.Mutex
	var lastEmit time.Time
	report := func() {
		if onProgress == nil {
			return
		}
		now := time.Now()
		throttleMu.Lock()
		if now.Sub(lastEmit) < 80*time.Millisecond {
			throttleMu.Unlock()
			return
		}
		lastEmit = now
		throttleMu.Unlock()
		var loaded int64
		for i := range slots {
			loaded += slots[i].Load()
		}
		onProgress(loaded, size)
	}

	parts := make([]completedPart, len(initResp.URLs))
	var mu sync.Mutex
	var firstErr error
	setErr := func(e error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = e
		}
	}

	if maxConcurrentParts <= 0 {
		maxConcurrentParts = 4
	}
	sem := make(chan struct{}, maxConcurrentParts)
	var wg sync.WaitGroup
	for i, p := range initResp.URLs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, p partURL) {
			defer wg.Done()
			defer func() { <-sem }()
			if firstErr != nil || ctx.Err() != nil {
				return
			}
			start := int64(i) * initResp.PartSize
			end := min(start+initResp.PartSize, size)
			// Give each part its own SectionReader so concurrent reads
			// don't fight over the underlying file offset.
			var body io.Reader = io.NewSectionReader(f, start, end-start)
			if onProgress != nil {
				body = &progressReader{r: body, slot: &slots[i], fn: report}
			}
			if c.uploadLimiter != nil {
				body = &limitedReader{r: body, lim: c.uploadLimiter}
			}
			etag, err := c.putPart(ctx, p.URL, body, end-start)
			if err != nil {
				setErr(err)
				return
			}
			parts[i] = completedPart{PartNumber: p.PartNumber, ETag: etag}
		}(i, p)
	}
	wg.Wait()

	if firstErr != nil {
		// Best-effort abort so the server releases the quota reservation.
		// Uses a fresh background context — the upload ctx may be cancelled.
		_ = c.do("POST", "/api/files/upload/abort", map[string]string{"uploadId": initResp.UploadID}, nil)
		return firstErr
	}
	if ctx.Err() != nil {
		_ = c.do("POST", "/api/files/upload/abort", map[string]string{"uploadId": initResp.UploadID}, nil)
		return ctx.Err()
	}
	return c.do("POST", "/api/files/upload/complete",
		completeReq{UploadID: initResp.UploadID, Parts: parts}, nil)
}

func (c *Client) putPart(ctx context.Context, url string, body io.Reader, size int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "PUT", url, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size
	if size == 0 {
		// Go treats a non-nil body with length 0 as unknown and sends it
		// chunked, which presigned S3 PUTs reject (411): send an explicit
		// empty body so the request carries Content-Length: 0.
		req.Body = http.NoBody
	}
	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(res.Body)
		return "", fmt.Errorf("part %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	etag := strings.Trim(res.Header.Get("ETag"), `"`)
	return etag, nil
}

func urlEscape(s string) string {
	// Thin wrapper so import set stays small. Matches the web client's
	// use of encodeURIComponent.
	var b strings.Builder
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == '~' {
			b.WriteRune(r)
			continue
		}
		for _, bt := range []byte(string(r)) {
			fmt.Fprintf(&b, "%%%02X", bt)
		}
	}
	return b.String()
}
