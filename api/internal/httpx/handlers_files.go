package httpx

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/yann/mist-drive/api/internal/events"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/users"
)

// renameCopyWorkers bounds how many CopyObject calls a folder rename runs
// concurrently against MinIO — fan-out without unbounded goroutines on
// folders with thousands of objects.
const renameCopyWorkers = 8

// copyFolderObjects copies every object in folderObjs from under oldPath
// to the equivalent path under newPath, fanning out across a bounded
// worker pool instead of one MinIO round-trip at a time. Returns the
// source keys that were copied successfully (safe to remove) and the
// first error encountered, if any; on error, copying still runs to
// completion for the remaining objects rather than aborting the batch
// (these are independent S3 calls, so there's nothing to roll back, and
// stopping early would leave the worker pool's already-in-flight calls
// to finish anyway).
func copyFolderObjects(ctx context.Context, s3c *s3x.Client, bucket, oldPath, newPath string, folderObjs []s3x.ObjectInfo) ([]string, error) {
	workers := min(renameCopyWorkers, len(folderObjs))

	work := make(chan s3x.ObjectInfo)
	go func() {
		defer close(work)
		for _, o := range folderObjs {
			work <- o
		}
	}()

	var mu sync.Mutex
	var oldKeys []string
	var firstErr error

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for o := range work {
				dstKey := newPath + "/" + strings.TrimPrefix(o.Key, oldPath+"/")
				err := s3c.CopyObject(ctx, bucket, o.Key, dstKey)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
				} else {
					oldKeys = append(oldKeys, o.Key)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	return oldKeys, firstErr
}

// sumObjectSizes totals the byte size of an object listing.
func sumObjectSizes(objs []s3x.ObjectInfo) int64 {
	var total int64
	for _, o := range objs {
		total += o.Size
	}
	return total
}

// recountUsedBytes re-derives a user's usedBytes from an authoritative
// full bucket listing and persists it. Keeps the counter honest across
// crashes / stray parts / partial deletes — but it's a full listing, so
// callers that already know the size delta of what changed (uploads
// completing, single-file/prefix deletes) should apply that delta via
// AddUsedBytes instead of paying for this. Reserved for recomputeUsage,
// which exists precisely to fix drift.
func (s *Server) recountUsedBytes(ctx context.Context, uid, bucket string) (total int64, count int, err error) {
	objs, err := s.S3.ListObjects(ctx, bucket, "")
	if err != nil {
		return 0, 0, err
	}
	total = sumObjectSizes(objs)
	if err := s.Users.SetUsedBytes(uid, total); err != nil {
		return 0, 0, err
	}
	return total, len(objs), nil
}

func (s *Server) listFiles(c *fiber.Ctx) error {
	// Login checks the version once, but a session outlives server updates.
	// The sync engine lists first and aborts its pass on error, so this keeps
	// an outdated desktop from touching any file. No version header = a desktop
	// older than this check. 401 so it falls back to its login screen.
	if c.Get("X-Client") == "desktop" && s.versionMismatch(c.Get("X-Client-Version")) {
		return fiber.NewError(fiber.StatusUnauthorized, s.outdatedMessage())
	}
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	prefix := c.Query("prefix", "")
	if prefix == "" && s.Events != nil {
		return s.listRoot(c, u.ID, u.Bucket())
	}
	objs, err := s.S3.ListObjects(c.Context(), u.Bucket(), prefix)
	if err != nil {
		return s.serverError("files: list objects", err)
	}
	objs, _ = splitTrash(objs)
	return c.JSON(fiber.Map{
		"objects":    objs,
		"processing": s.listProcessing(u.ID),
	})
}

func (s *Server) mkdir(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := c.BodyParser(&body); err != nil || strings.TrimSpace(body.Path) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing path")
	}
	if hasDotDotSegment(body.Path) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid path")
	}
	if inTrash(body.Path) {
		return errTrashPath()
	}
	key := strings.Trim(body.Path, "/") + "/.keep"
	prefix := strings.Trim(body.Path, "/")
	if s.isProcessingBlocked(u.ID, prefix) {
		return fiber.NewError(fiber.StatusConflict, "destination is currently being processed")
	}
	if err := s.S3.PutEmptyObject(c.Context(), u.Bucket(), key); err != nil {
		return s.serverError("files: mkdir", err)
	}
	s.publishChange(u.ID)
	return c.JSON(fiber.Map{"ok": true})
}

// deleteFile moves a file (key) or folder (prefix) to the trash.
func (s *Server) deleteFile(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	// Cloned: fiber reuses the request buffer, the moves can outlive the request.
	key, prefix := strings.Clone(c.Query("key")), strings.Clone(c.Query("prefix"))
	if key == "" && prefix == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing key or prefix")
	}
	if hasDotDotSegment(key) || hasDotDotSegment(prefix) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid key or prefix")
	}
	if prefix != "" {
		return s.deletePrefix(c, u, prefix)
	}
	return s.deleteKey(c, u, key)
}

func (s *Server) deletePrefix(c *fiber.Ctx, u *users.User, prefix string) error {
	// Always a whole folder: a bare "Do" must not match "Docs/".
	prefix = normPrefix(prefix + "/")
	if prefix == "" {
		return fiber.NewError(fiber.StatusBadRequest, "invalid key or prefix")
	}
	if inTrash(prefix) {
		return errTrashPath()
	}
	folder := strings.TrimSuffix(prefix, "/")
	if s.isProcessingBlocked(u.ID, folder) {
		return fiber.NewError(fiber.StatusConflict, "resource is currently being processed")
	}
	// Always refused in synced folders: the sync engine deletes file by file.
	if err := s.rejectSynced(c, u, prefix); err != nil {
		return err
	}
	objs, err := s.S3.ListObjects(c.Context(), u.Bucket(), prefix)
	if err != nil {
		return s.serverError("files: delete list objects", err)
	}
	now := time.Now()
	var markers []string
	var moves []objectMove
	for _, o := range objs {
		if isMarkerKey(o.Key) {
			markers = append(markers, o.Key)
		} else {
			moves = append(moves, objectMove{src: o, dst: trashKey(now, o.Key)})
		}
	}
	if err := s.S3.RemoveObjects(c.Context(), u.Bucket(), markers); err != nil {
		return s.serverError("files: delete remove markers", err)
	}
	return s.runMoves(c, u.ID, u.Bucket(), folder, trashUIWait, moves)
}

func (s *Server) deleteKey(c *fiber.Ctx, u *users.User, key string) error {
	if inTrash(key) {
		return errTrashPath()
	}
	if s.isProcessingBlocked(u.ID, key) {
		return fiber.NewError(fiber.StatusConflict, "resource is currently being processed")
	}
	obj, err := s.S3.Stat(c.Context(), u.Bucket(), key)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "not found")
	}
	// In a synced folder the caller must name the version it deletes: the
	// sync engine does, a plain delete doesn't.
	wait := trashUIWait
	if want := ifMatch(c); want == "" {
		if err := s.rejectSynced(c, u, key+"/"); err != nil {
			return err
		}
	} else if want != obj.ETag {
		return fiber.NewError(fiber.StatusPreconditionFailed, "file changed since last sync")
	} else {
		// The engine must not see success before the file is really gone: it
		// would find it listed on its next pass and download it again.
		wait = 0
	}
	if isMarkerKey(key) {
		if err := s.S3.RemoveObject(c.Context(), u.Bucket(), key); err != nil {
			return s.serverError("files: delete marker", err)
		}
		s.publishChange(u.ID)
		return c.JSON(fiber.Map{"ok": true, "count": 1})
	}
	obj.Key = key
	return s.runMoves(c, u.ID, u.Bucket(), key, wait, []objectMove{{src: obj, dst: trashKey(time.Now(), key)}})
}

// recomputeUsage re-derives the caller's usedBytes from an authoritative
// S3 listing. Useful after enabling compression, recovering from a
// crash, or any time the counter drifts from reality.
func (s *Server) recomputeUsage(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	total, count, err := s.recountUsedBytes(c.Context(), u.ID, u.Bucket())
	if err != nil {
		return s.serverError("files: recompute usage", err)
	}
	return c.JSON(fiber.Map{"ok": true, "usedBytes": total, "count": count})
}

func (s *Server) download(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	key := c.Query("key")
	if key == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing key")
	}
	if hasDotDotSegment(key) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid key")
	}
	url, err := s.S3.PresignGet(c.Context(), u.Bucket(), key, s.Cfg.PresignDownload)
	if err != nil {
		return s.serverError("files: presign download", err)
	}
	return c.JSON(fiber.Map{"url": url})
}

// downloadZip streams a zip archive of every object under `prefix`.
// Store (no compression) — most user files are already compressed.
// Streams through a pipe so memory stays flat.
func (s *Server) downloadZip(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	return s.streamZip(c, u, c.Query("prefix", ""))
}

// downloadZipTicket mints a short-lived single-use ticket so the browser
// can stream a zip via plain navigation without putting the session JWT
// in the URL. Authenticated (Authorization header) — runs under /api.
func (s *Server) downloadZipTicket(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	var body struct {
		Prefix string `json:"prefix"`
	}
	_ = c.BodyParser(&body)
	ticket, err := s.dlGuard().Issue(u.ID, body.Prefix)
	if err != nil {
		return s.serverError("files: issue download ticket", err)
	}
	return c.JSON(fiber.Map{"ticket": ticket})
}

// downloadZipByTicket streams a zip authorized solely by a ticket. It
// lives OUTSIDE the /api group (top-level route) so no JWT auth runs —
// the ticket is the credential. Prefix comes from the ticket, never the
// query, so a ticket authorizes exactly one download.
func (s *Server) downloadZipByTicket(c *fiber.Ctx) error {
	uid, prefix, ok := s.dlGuard().Consume(c.Query("ticket"))
	if !ok {
		return fiber.NewError(fiber.StatusUnauthorized, "invalid or expired download ticket")
	}
	u, err := s.Users.GetByID(uid)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	return s.streamZip(c, u, prefix)
}

// streamZip is the shared archive-streaming core used by both the
// header-authenticated route (desktop) and the ticket route (browser).
func (s *Server) streamZip(c *fiber.Ctx, u *users.User, prefix string) error {
	objs, err := s.S3.ListObjects(c.Context(), u.Bucket(), prefix)
	if err != nil {
		return s.serverError("files: zip list objects", err)
	}
	objs, _ = splitTrash(objs)
	if len(objs) == 0 {
		return fiber.NewError(fiber.StatusNotFound, "no objects under prefix")
	}
	total := sumObjectSizes(objs)
	if s.Cfg.MaxZipBytes > 0 && total > s.Cfg.MaxZipBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "folder exceeds MAX_ZIP_BYTES")
	}

	filename := zipFilename(prefix)
	c.Set(fiber.HeaderContentType, "application/zip")
	c.Set(fiber.HeaderContentDisposition, `attachment; filename="`+filename+`"`)

	// Wall-time ceiling for the whole stream. This — not the download
	// ticket's TTL — is what bounds a big/slow transfer; the ticket is
	// validated once up front and plays no part during streaming.
	timeout := s.Cfg.ZipStreamTimeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	bucket := u.Bucket()
	prefix = strings.Clone(prefix) // request buffer, the goroutine can outlive it
	// A pipe, not SetBodyStreamWriter: only a reader error makes fasthttp cut
	// the connection, so the client sees a failed download, not a short zip.
	pr, pw := io.Pipe()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		err := s.writeZip(ctx, pw, bucket, prefix, objs)
		// ErrClosedPipe: the client went away.
		if err != nil && !errors.Is(err, io.ErrClosedPipe) && s.Log != nil {
			s.Log.Error("files: zip stream: %v", err)
		}
		pw.CloseWithError(err) // nil = clean EOF
	}()
	c.Context().SetBodyStream(pr, -1)
	return nil
}

// writeZip archives objs into w. On error the archive is left unfinished:
// closing it would make an incomplete zip look valid.
func (s *Server) writeZip(ctx context.Context, w io.Writer, bucket, prefix string, objs []s3x.ObjectInfo) error {
	zw := zip.NewWriter(w)
	for _, o := range objs {
		if isMarkerKey(o.Key) {
			continue
		}
		rel := strings.TrimPrefix(o.Key, prefix)
		if rel == "" {
			rel = path.Base(o.Key)
		}
		entry, err := zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Store, Modified: o.LastModified})
		if err != nil {
			return fmt.Errorf("add %s: %w", o.Key, err)
		}
		rc, err := s.S3.GetObject(ctx, bucket, o.Key)
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
		_, err = io.Copy(entry, rc)
		_ = rc.Close()
		if err != nil {
			return fmt.Errorf("copy %s: %w", o.Key, err)
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finish zip: %w", err)
	}
	return nil
}

// zipFilename derives a friendly archive name from the prefix.
// `foo/bar/` -> "bar.zip"; empty prefix -> "download.zip".
func zipFilename(prefix string) string {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return "download.zip"
	}
	parts := strings.Split(p, "/")
	return parts[len(parts)-1] + ".zip"
}

func (s *Server) renameFile(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	var body struct {
		Path    string `json:"path"`
		NewName string `json:"newName"`
	}
	if err := c.BodyParser(&body); err != nil || strings.TrimSpace(body.Path) == "" || strings.TrimSpace(body.NewName) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing path or newName")
	}
	oldPath := strings.Trim(body.Path, "/")
	newName := strings.TrimSpace(body.NewName)
	if strings.Contains(newName, "/") {
		return fiber.NewError(fiber.StatusBadRequest, "newName must not contain slashes")
	}
	if hasDotDotSegment(oldPath) || hasDotDotSegment(newName) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid path or newName")
	}

	// New path = same parent directory + new name
	parent := ""
	if i := strings.LastIndex(oldPath, "/"); i >= 0 {
		parent = oldPath[:i]
	}
	newPath := newName
	if parent != "" {
		newPath = parent + "/" + newName
	}
	if inTrash(oldPath) || inTrash(newPath) {
		return errTrashPath()
	}
	if oldPath == newPath {
		return c.JSON(fiber.Map{"ok": true})
	}

	if err := s.rejectSynced(c, u, oldPath+"/"); err != nil {
		return err
	}

	bucket := u.Bucket()
	// Determine if source is a file or folder; collect children for folders.
	src, statErr := s.S3.Stat(c.Context(), bucket, oldPath)
	isFile := statErr == nil
	var folderObjs []s3x.ObjectInfo
	if !isFile {
		var lerr error
		folderObjs, lerr = s.S3.ListObjects(c.Context(), bucket, oldPath+"/")
		if lerr != nil || len(folderObjs) == 0 {
			return fiber.NewError(fiber.StatusNotFound, "not found")
		}
	}

	// Guard: reject if source is already being processed
	if s.isProcessingBlocked(u.ID, oldPath) {
		return fiber.NewError(fiber.StatusConflict, "resource is currently being processed")
	}

	// Collision check
	if isFile {
		if _, err := s.S3.Stat(c.Context(), bucket, newPath); err == nil {
			return fiber.NewError(fiber.StatusConflict, "a file with that name already exists")
		}
	} else {
		if existing, _ := s.S3.ListObjects(c.Context(), bucket, newPath+"/"); len(existing) > 0 {
			return fiber.NewError(fiber.StatusConflict, "a folder with that name already exists")
		}
		if _, err := s.S3.Stat(c.Context(), bucket, newPath); err == nil {
			return fiber.NewError(fiber.StatusConflict, "a file with that name already exists")
		}
	}

	if !s.tryProcessing(u.ID, oldPath) {
		return fiber.NewError(fiber.StatusConflict, "resource is currently being processed")
	}
	// The whole size at once: originals are only removed after every copy.
	copySize := src.Size
	if !isFile {
		copySize = sumObjectSizes(folderObjs)
	}
	if !s.reserveDisk(copySize) {
		s.removeProcessing(u.ID, oldPath)
		return fiber.NewError(fiber.StatusInsufficientStorage,
			"not enough disk space to rename (would require a temporary copy)")
	}
	// Publish immediately so all clients see the processing state.
	s.publishChange(u.ID)

	uid := u.ID
	go func() {
		ctx := context.Background()
		var renameErr error

		if isFile {
			if renameErr = s.S3.CopyObject(ctx, bucket, oldPath, newPath); renameErr == nil {
				renameErr = s.S3.RemoveObject(ctx, bucket, oldPath)
			}
		} else {
			oldKeys, copyErr := copyFolderObjects(ctx, s.S3, bucket, oldPath, newPath, folderObjs)
			renameErr = copyErr
			// Match the previous sequential behavior: only remove the old
			// objects once every copy in the folder succeeded. A partial
			// failure leaves the source folder untouched (some objects now
			// duplicated at the destination) rather than silently deleting
			// originals whose copy never happened or errored.
			if renameErr == nil {
				renameErr = s.S3.RemoveObjects(ctx, bucket, oldKeys)
			}
		}

		// Before publishing: clients re-list on the event and must not see it
		// as still processing.
		s.disk.Release(copySize)
		s.removeProcessing(uid, oldPath)
		if renameErr != nil {
			if s.Events != nil {
				s.Events.Publish(uid, events.Event{
					Type:    events.RenameError,
					Message: renameErr.Error(),
					Path:    oldPath,
				})
			}
		} else {
			s.publishChange(uid)
		}
	}()

	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"ok": true})
}
