package httpx

import (
	"context"
	"path"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/users"
)

// syncMarkerSuffix ends the key of the empty object a desktop client puts at
// the root of every folder it syncs.
const syncMarkerSuffix = "/.mistsync"

// normPrefix cleans a client-supplied S3 prefix ("/Docs//" becomes "Docs/")
// so odd spellings can't dodge the sync lock. A trailing slash is kept: "Docs"
// also matches "Docs2/" in S3, "Docs/" does not.
func normPrefix(p string) string {
	out := strings.TrimPrefix(path.Clean("/"+p), "/")
	if out != "" && strings.HasSuffix(p, "/") {
		out += "/"
	}
	return out
}

// touchesSyncRoot reports whether a prefix is inside a sync root, is one, or
// contains one. For a single file or folder pass its path + "/".
func touchesSyncRoot(objs []s3x.ObjectInfo, prefix string) bool {
	prefix = normPrefix(prefix)
	for _, o := range objs {
		dir, ok := strings.CutSuffix(o.Key, syncMarkerSuffix)
		if !ok {
			continue
		}
		root := dir + "/"
		if strings.HasPrefix(prefix, root) || strings.HasPrefix(root, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) inSyncRoot(ctx context.Context, u *users.User, prefix string) (bool, error) {
	entry, err := s.rootListing(ctx, u.ID, u.Bucket())
	if err != nil {
		return false, err
	}
	return touchesSyncRoot(entry.objects, prefix), nil
}

// rejectSynced answers 409 when prefix touches a sync root: those files are
// managed from the computers syncing them.
func (s *Server) rejectSynced(c *fiber.Ctx, u *users.User, prefix string) error {
	synced, err := s.inSyncRoot(c.Context(), u, prefix)
	if err != nil {
		return s.serverError("files: check sync roots", err)
	}
	if synced {
		return errSynced()
	}
	return nil
}

func errSynced() error {
	return fiber.NewError(fiber.StatusConflict, "synced folder: rename or delete from a computer that syncs it")
}

// ifMatch returns the bare etag of the If-Match header, "" when absent.
func ifMatch(c *fiber.Ctx) string {
	return strings.Trim(strings.TrimPrefix(c.Get(fiber.HeaderIfMatch), "W/"), `"`)
}
