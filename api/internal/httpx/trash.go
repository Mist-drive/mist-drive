package httpx

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/yann/mist-drive/api/internal/events"
	"github.com/yann/mist-drive/api/internal/s3x"
)

// Deleted files move to .trash/<deletion unix ms>/<original key>: the path is
// the only record needed to list and restore them. They stay in the bucket, so
// they keep counting against the quota until purged.
const trashPrefix = ".trash/"

// trashUIWait is how long a user action waits for its moves before they carry
// on in the background (S3 has no rename: a move is a full copy).
const trashUIWait = 2 * time.Second

var (
	errObjectChanged = errors.New("file changed while being moved")
	errNoSpace       = errors.New("not enough disk space to move the file (needs a temporary copy)")
)

func trashKey(at time.Time, key string) string {
	return trashPrefix + strconv.FormatInt(at.UnixMilli(), 10) + "/" + normPrefix(key)
}

// parseTrashKey is the inverse of trashKey. Anything else under .trash/ (a
// user folder that predates this feature) is not trash and stays visible.
func parseTrashKey(key string) (at int64, orig string, ok bool) {
	rest, ok := strings.CutPrefix(key, trashPrefix)
	if !ok {
		return 0, "", false
	}
	ts, orig, ok := strings.Cut(rest, "/")
	if !ok || orig == "" {
		return 0, "", false
	}
	at, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || at <= 0 {
		return 0, "", false
	}
	return at, orig, true
}

// splitTrash separates a listing into the user's files and the trash.
func splitTrash(objs []s3x.ObjectInfo) (files, trash []s3x.ObjectInfo) {
	files = make([]s3x.ObjectInfo, 0, len(objs))
	for _, o := range objs {
		if _, _, ok := parseTrashKey(o.Key); ok {
			trash = append(trash, o)
		} else {
			files = append(files, o)
		}
	}
	return files, trash
}

// inTrash reports whether a client-supplied path points at or into .trash/,
// which only the trash endpoints may touch.
func inTrash(p string) bool {
	return strings.HasPrefix(normPrefix(p+"/"), trashPrefix)
}

func errTrashPath() error {
	return fiber.NewError(fiber.StatusBadRequest, "reserved path: .trash")
}

// isMarkerKey matches internal empty objects, deleted for good: a trashed
// .mistsync or .keep means nothing.
func isMarkerKey(key string) bool {
	return strings.HasSuffix(key, "/.keep") || strings.HasSuffix(key, syncMarkerSuffix)
}

type objectMove struct {
	src s3x.ObjectInfo
	dst string
}

// moveObject copies then removes. The source is only removed if it is still
// the version that was copied, so a concurrent upload is never lost.
func (s *Server) moveObject(ctx context.Context, bucket string, m objectMove) error {
	if !s.reserveDisk(m.src.Size) {
		return errNoSpace
	}
	err := s.S3.CopyObject(ctx, bucket, m.src.Key, m.dst)
	s.disk.Release(m.src.Size) // written (or failed): the real free space tells now
	if err != nil {
		return fmt.Errorf("move: %w", err)
	}
	now, err := s.S3.Stat(ctx, bucket, m.src.Key)
	if err != nil {
		// Maybe gone: the copy could be the last one, keep it.
		return fmt.Errorf("move: check source: %w", err)
	}
	if now.ETag != m.src.ETag {
		if err := s.S3.RemoveObject(ctx, bucket, m.dst); err != nil {
			return fmt.Errorf("move: drop outdated copy: %w", err)
		}
		return errObjectChanged
	}
	if err := s.S3.RemoveObject(ctx, bucket, m.src.Key); err != nil {
		return fmt.Errorf("move: %w", err)
	}
	return nil
}

// moveAll runs the moves on a bounded worker pool. Each file moves on its own:
// a failure leaves that file where it was and doesn't stop the others.
func (s *Server) moveAll(ctx context.Context, bucket string, moves []objectMove) error {
	work := make(chan objectMove)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range min(renameCopyWorkers, len(moves)) {
		wg.Go(func() {
			for m := range work {
				if err := s.moveObject(ctx, bucket, m); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}
		})
	}
	for _, m := range moves {
		work <- m
	}
	close(work)
	wg.Wait()
	return firstErr
}

// runMoves executes moves with lockPath marked as processing. It answers 200
// when done, or 202 after wait (0 = no limit) while they finish in the
// background; a late failure is pushed as a trash-error event.
func (s *Server) runMoves(c *fiber.Ctx, uid, bucket, lockPath string, wait time.Duration, moves []objectMove) error {
	if !s.tryProcessing(uid, lockPath) {
		return fiber.NewError(fiber.StatusConflict, "resource is currently being processed")
	}
	done := make(chan error, 1)
	var detached atomic.Bool
	go func() {
		err := s.moveAll(context.Background(), bucket, moves)
		s.removeProcessing(uid, lockPath)
		// Even on error: some files may have moved.
		s.publishChange(uid)
		if err != nil && detached.Load() {
			if s.Log != nil {
				s.Log.Error("trash: move: %v", err)
			}
			if s.Events != nil {
				s.Events.Publish(uid, events.Event{Type: events.TrashError, Message: moveErrorText(err), Path: lockPath})
			}
		}
		done <- err
	}()

	var timeout <-chan time.Time
	if wait > 0 {
		timeout = time.After(wait)
	}
	select {
	case err := <-done:
		switch {
		case errors.Is(err, errObjectChanged):
			return fiber.NewError(fiber.StatusPreconditionFailed, moveErrorText(err))
		case errors.Is(err, errNoSpace):
			return fiber.NewError(fiber.StatusInsufficientStorage, moveErrorText(err))
		case err != nil:
			return s.serverError("trash: move", err)
		}
		return c.JSON(fiber.Map{"ok": true, "count": len(moves)})
	case <-timeout:
		detached.Store(true)
		s.publishChange(uid) // show the processing state
		return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"ok": true, "count": len(moves)})
	}
}

// moveErrorText keeps S3 internals out of client-facing messages.
func moveErrorText(err error) string {
	for _, known := range []error{errObjectChanged, errNoSpace} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "some files could not be moved"
}

type trashItem struct {
	Path      string `json:"path"` // original key
	Size      int64  `json:"size"`
	DeletedAt int64  `json:"deletedAt"` // unix ms, with path identifies the item
}

func (s *Server) listTrash(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	entry, err := s.rootListing(c.Context(), u.ID, u.Bucket())
	if err != nil {
		return s.serverError("trash: list", err)
	}
	items := make([]trashItem, 0, len(entry.trash))
	for _, o := range entry.trash {
		if at, orig, ok := parseTrashKey(o.Key); ok {
			items = append(items, trashItem{Path: orig, Size: o.Size, DeletedAt: at})
		}
	}
	return c.JSON(fiber.Map{"items": items, "processing": s.listProcessing(u.ID)})
}

// selectTrash picks one item (at > 0) or everything under a folder (at == 0).
func selectTrash(trash []s3x.ObjectInfo, p string, at int64) []s3x.ObjectInfo {
	var out []s3x.ObjectInfo
	for _, o := range trash {
		oAt, orig, ok := parseTrashKey(o.Key)
		if !ok {
			continue
		}
		if at > 0 && oAt == at && orig == p || at == 0 && strings.HasPrefix(orig, p+"/") {
			out = append(out, o)
		}
	}
	return out
}

// newestOnly keeps the last deleted version of each path.
func newestOnly(trash []s3x.ObjectInfo) []s3x.ObjectInfo {
	best := map[string]int{} // path → index in out
	out := make([]s3x.ObjectInfo, 0, len(trash))
	for _, o := range trash {
		at, orig, _ := parseTrashKey(o.Key)
		i, seen := best[orig]
		if !seen {
			best[orig] = len(out)
			out = append(out, o)
			continue
		}
		if prev, _, _ := parseTrashKey(out[i].Key); at > prev {
			out[i] = o
		}
	}
	return out
}

// restoreName returns key, or "name (restored 2006-01-02).ext" when taken:
// restoring never overwrites.
func restoreName(key string, taken map[string]bool, now time.Time) string {
	if !taken[key] {
		return key
	}
	dir, file := path.Split(key)
	ext := path.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	for i := 1; ; i++ {
		n := ""
		if i > 1 {
			n = " " + strconv.Itoa(i)
		}
		cand := fmt.Sprintf("%s%s (restored %s%s)%s", dir, stem, now.Format("2006-01-02"), n, ext)
		if !taken[cand] {
			return cand
		}
	}
}

func (s *Server) restoreTrash(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	var r struct {
		Path string `json:"path"`
		At   int64  `json:"at"` // 0 = folder: newest version of each file in it
	}
	if err := c.BodyParser(&r); err != nil || r.At < 0 {
		return fiber.NewError(fiber.StatusBadRequest, "bad body")
	}
	p := strings.Trim(r.Path, "/")
	if p == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing path")
	}
	// Fresh listing, not the cache: it decides which names are free.
	objs, err := s.S3.ListObjects(c.Context(), u.Bucket(), "")
	if err != nil {
		return s.serverError("trash: list", err)
	}
	files, trash := splitTrash(objs)
	picked := newestOnly(selectTrash(trash, p, r.At))
	if len(picked) == 0 {
		return fiber.NewError(fiber.StatusNotFound, "not in trash")
	}
	taken := make(map[string]bool, len(files))
	for _, o := range files {
		taken[o.Key] = true
	}
	now := time.Now()
	moves := make([]objectMove, 0, len(picked))
	for _, o := range picked {
		_, orig, _ := parseTrashKey(o.Key)
		dst := restoreName(orig, taken, now)
		taken[dst] = true
		moves = append(moves, objectMove{src: o, dst: dst})
	}
	return s.runMoves(c, u.ID, u.Bucket(), p, trashUIWait, moves)
}

// purgeTrash deletes for good: one item (path+at), a folder (path) or the
// whole trash (all=true, explicit so a missing path can't empty it).
func (s *Server) purgeTrash(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "no user")
	}
	p := strings.Trim(c.Query("path"), "/")
	all := c.Query("all") == "true"
	if all == (p != "") {
		return fiber.NewError(fiber.StatusBadRequest, "need either path or all=true")
	}
	var at int64
	if v := c.Query("at"); v != "" {
		if at, err = strconv.ParseInt(v, 10, 64); err != nil || at <= 0 {
			return fiber.NewError(fiber.StatusBadRequest, "bad at")
		}
	}
	objs, err := s.S3.ListObjects(c.Context(), u.Bucket(), trashPrefix)
	if err != nil {
		return s.serverError("trash: list", err)
	}
	_, picked := splitTrash(objs)
	if !all {
		picked = selectTrash(picked, p, at)
	}
	keys := make([]string, 0, len(picked))
	for _, o := range picked {
		keys = append(keys, o.Key)
	}
	if err := s.S3.RemoveObjects(c.Context(), u.Bucket(), keys); err != nil {
		// Unknown how many went through: recount instead of guessing.
		if _, _, rerr := s.recountUsedBytes(c.Context(), u.ID, u.Bucket()); rerr != nil {
			err = errors.Join(err, rerr)
		}
		s.publishChange(u.ID)
		return s.serverError("trash: purge", err)
	}
	freed := sumObjectSizes(picked)
	if err := s.Users.AddUsedBytes(u.ID, -freed); err != nil {
		return s.serverError("trash: update usage", err)
	}
	s.publishChange(u.ID)
	return c.JSON(fiber.Map{"ok": true, "count": len(picked), "freed": freed})
}
