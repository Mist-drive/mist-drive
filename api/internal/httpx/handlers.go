// Package httpx wires the HTTP surface of the API. Handlers are split
// across sibling files by concern:
//
//	handlers_auth.go   — login, me
//	handlers_refresh.go — refresh sessions (web), logout
//	handlers_files.go  — list, delete, download(-zip)
//	trash.go           — trash list, restore, purge
//	handlers_upload.go — multipart init/complete/abort
//	handlers_admin.go  — user CRUD
//	handlers_ws.go     — websocket push channel
//
// Everything below is the only glue that needs to touch more than one
// of them: the Server struct and the route registration.
package httpx

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	fiberauth "github.com/creativeyann17/go-fiber-auth"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
	"github.com/yann/mist-drive/api/internal/compress"
	"github.com/yann/mist-drive/api/internal/config"
	"github.com/yann/mist-drive/api/internal/events"
	"github.com/yann/mist-drive/api/internal/features"
	"github.com/yann/mist-drive/api/internal/logger"
	"github.com/yann/mist-drive/api/internal/notify"
	"github.com/yann/mist-drive/api/internal/quota"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/sessions"
	"github.com/yann/mist-drive/api/internal/uploads"
	"github.com/yann/mist-drive/api/internal/users"
)

type Server struct {
	Cfg           *config.Config
	Users         *users.Store
	Sessions      *sessions.Store // nil disables refresh sessions
	S3            *s3x.Client
	Uploads       *uploads.Store
	Reservations  *quota.Reservations
	disk          quota.DiskGuard // bytes being copied by trash moves and renames, all users
	Events        *events.Hub
	Log           *logger.Logger
	Version       string
	Features      features.Features
	Mailer        *notify.Mailer
	CompressQueue *compress.Queue
	throttle      *fiberauth.LoginThrottle
	throttleOnce  sync.Once
	dlTickets     *fiberauth.TicketStore
	dlOnce        sync.Once
	bootTime      time.Time // tokens issued before this are rejected (set in Register)
	lists         listCache // whole-bucket listings, see listRoot
	procMu        sync.RWMutex
	processing    map[string]map[string]bool // userID → processing path prefixes
}

// loginGuard lazily builds the login throttle. Lazy so a bare
// Server{} (constructed directly in some unit tests) still works
// without an explicit init step.
func (s *Server) loginGuard() *fiberauth.LoginThrottle {
	s.throttleOnce.Do(func() {
		if s.throttle == nil {
			s.throttle = fiberauth.NewLoginThrottle(fiberauth.LoginThrottleConfig{})
		}
	})
	return s.throttle
}

// dlGuard lazily builds the download-ticket store. Same lazy-init
// rationale as loginGuard.
func (s *Server) dlGuard() *fiberauth.TicketStore {
	s.dlOnce.Do(func() {
		if s.dlTickets == nil {
			s.dlTickets = fiberauth.NewTicketStore(60 * time.Second)
		}
	})
	return s.dlTickets
}

// loginLocked/loginFail/loginSucceeded keep the pre-migration call shape
// used across handlers_auth.go.
func (s *Server) loginLocked(login, ip string) (bool, time.Duration) {
	return s.loginGuard().Locked(login, ip)
}

func (s *Server) loginFail(login, ip string) int {
	return s.loginGuard().Fail(login, ip)
}

func (s *Server) loginSucceeded(login string) {
	s.loginGuard().Succeeded(login)
}

// secWarn emits a structured WARN security event. No-ops when Log is nil
// (e.g. in unit tests that create a bare Server{}).
func (s *Server) secWarn(msg string, args ...any) {
	if s.Log != nil {
		s.Log.LogAttrs(slog.LevelWarn, msg, args...)
	}
}

// serverError logs an internal error with full detail (S3/MinIO/disk
// messages can include bucket names, paths, or other backend internals
// that shouldn't reach the client) and returns a generic 500. Use this
// instead of fiber.NewError(fiber.StatusInternalServerError, err.Error())
// so failures are actually diagnosable server-side instead of only
// visible in the client's response body.
func (s *Server) serverError(context string, err error) error {
	if s.Log != nil {
		s.Log.Error("%s: %v", context, err)
	}
	return fiber.NewError(fiber.StatusInternalServerError, "internal error")
}

// hasDotDotSegment reports whether key contains a ".." path segment —
// a real parent-directory traversal, not merely consecutive dots inside
// an otherwise legitimate name (e.g. "archive..tar.gz", "v1..2"). A
// plain strings.Contains(key, "..") rejects those valid filenames;
// splitting on "/" and comparing whole segments stays precise while
// still catching "../", "/..", "a/../b", and a bare "..".
func hasDotDotSegment(key string) bool {
	return slices.Contains(strings.Split(key, "/"), "..")
}

func (s *Server) TokenVersionMiddleware() fiber.Handler {
	return func(c *fiber.Ctx) error {
		u, err := s.Users.GetByID(UID(c))
		if err != nil || tokenVer(c) < u.TokenVersion {
			return fiber.NewError(fiber.StatusUnauthorized, "session revoked, please log in again")
		}
		return c.Next()
	}
}

func (s *Server) Register(app *fiber.App) {
	// Truncate to whole seconds: JWT iat is stored as Unix seconds, so
	// sub-second precision on bootTime would cause false 401s for tokens
	// issued in the same second the server started.
	// Dev builds skip the check entirely (zero time is before any real iat).
	var bootTime time.Time
	if s.Version != "dev" {
		bootTime = time.Now().Truncate(time.Second)
	}
	s.bootTime = bootTime // wsHandler re-runs the same check during first-message auth

	app.Get("/health", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"ok": true, "version": s.Version, "features": s.Features})
	})
	app.Post("/auth/login", s.login)
	app.Post("/auth/refresh", s.refresh)
	app.Post("/auth/logout", s.logout)
	// Zip stream authorized by a single-use ticket (not the JWT). Lives
	// OUTSIDE /api on purpose: the /api group's AuthMiddleware runs for
	// every /api/* path, so a no-JWT route must sit at top level. The
	// browser mints a ticket at POST /api/files/download-zip-ticket
	// (authenticated) then navigates here — keeping the JWT out of the URL.
	app.Get("/download-zip", s.downloadZipByTicket)
	// WebSocket push channel. Also top-level (no /api auth): the handshake
	// can't carry an Authorization header and we no longer accept the JWT
	// as a query param, so the client authenticates by sending
	// {"type":"auth","token":"<jwt>"} as its first frame — validated in
	// wsHandler within a short deadline before joining the hub.
	app.Get("/ws", func(c *fiber.Ctx) error {
		if websocket.IsWebSocketUpgrade(c) {
			return c.Next()
		}
		return fiber.ErrUpgradeRequired
	}, websocket.New(s.wsHandler))

	api := app.Group("/api", AuthMiddleware(s.Cfg.JWTSecret, bootTime, s.Log), s.TokenVersionMiddleware())
	api.Get("/me", s.me)
	api.Get("/login-history", s.loginHistory)
	api.Put("/me/email", s.updateEmail)
	api.Put("/me/password", s.changePassword)
	api.Post("/me/logout-all", s.logoutAll)

	files := api.Group("/files")
	files.Get("/", s.listFiles)
	files.Delete("/", s.deleteFile)
	files.Get("/download", s.download)
	files.Get("/download-zip", s.downloadZip) // header-authed (desktop)
	files.Post("/download-zip-ticket", s.downloadZipTicket)
	files.Post("/upload/init", s.uploadInit)
	files.Post("/upload/complete", s.uploadComplete)
	files.Post("/upload/abort", s.uploadAbort)
	files.Post("/mkdir", s.mkdir)
	files.Post("/rename", s.renameFile)
	files.Post("/recompute-usage", s.recomputeUsage)
	files.Get("/preview", s.previewFile)

	trash := api.Group("/trash")
	trash.Get("/", s.listTrash)
	trash.Post("/restore", s.restoreTrash)
	trash.Delete("/", s.purgeTrash)

	totp := api.Group("/totp")
	totp.Get("/setup", s.totpSetup)
	totp.Post("/enable", s.totpEnable)
	totp.Delete("/disable", s.totpDisable)
	totp.Post("/regen-backup", s.totpRegenBackup)

	sessions := api.Group("/sessions")
	sessions.Get("/", s.listSessions)
	sessions.Delete("/:id", s.revokeSession)

	devices := api.Group("/devices")
	devices.Get("/", s.listDevices)
	devices.Delete("/", s.revokeAllDevices)
	devices.Delete("/:id", s.revokeDevice)

	admin := api.Group("/admin", AdminOnly)
	admin.Get("/users", s.adminListUsers)
	admin.Post("/users", s.adminCreateUser)
	admin.Patch("/users/:id/quota", s.adminPatchQuota)
	admin.Delete("/users/:id", s.adminDeleteUser)
	admin.Post("/sessions/revoke-all", s.adminRevokeAllSessions)
}

// currentUser is the tiny helper every authenticated handler uses to
// resolve the caller. Kept in the glue file so every split can reach
// it without circular imports.
func (s *Server) currentUser(c *fiber.Ctx) (*users.User, error) {
	return s.Users.GetByID(UID(c))
}

// publishChange is the one-liner every mutating handler calls after
// a successful write. Centralised so we don't forget on a code path.
func (s *Server) publishChange(uid string) {
	if s.Events != nil {
		s.Events.Publish(uid, events.Event{Type: events.FilesChanged})
	}
}

func (s *Server) addProcessing(userID, prefix string) {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	s.addProcessingLocked(userID, prefix)
}

func (s *Server) addProcessingLocked(userID, prefix string) {
	if s.processing == nil {
		s.processing = make(map[string]map[string]bool)
	}
	if s.processing[userID] == nil {
		s.processing[userID] = make(map[string]bool)
	}
	s.processing[userID][prefix] = true
}

// tryProcessing marks prefix as processing unless it, a parent or a child
// already is, atomically so two identical requests can't both start.
func (s *Server) tryProcessing(userID, prefix string) bool {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	if s.processingBlockedLocked(userID, prefix) {
		return false
	}
	s.addProcessingLocked(userID, prefix)
	return true
}

// reserveDisk books size bytes for a server-side copy, false when the disk
// can't hold it. The caller releases them with s.disk.Release.
func (s *Server) reserveDisk(size int64) bool {
	return s.disk.TryReserve(func() int64 { return quota.DiskFree(s.Cfg.DataDir) }, size)
}

func (s *Server) removeProcessing(userID, prefix string) {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	if s.processing == nil {
		return
	}
	delete(s.processing[userID], prefix)
	if len(s.processing[userID]) == 0 {
		delete(s.processing, userID)
	}
}

func (s *Server) isProcessingBlocked(userID, key string) bool {
	s.procMu.RLock()
	defer s.procMu.RUnlock()
	return s.processingBlockedLocked(userID, key)
}

// processingBlockedLocked also matches children: acting on a folder while a
// file in it is being moved would copy that file twice.
func (s *Server) processingBlockedLocked(userID, key string) bool {
	for prefix := range s.processing[userID] {
		if key == prefix || strings.HasPrefix(key, prefix+"/") || strings.HasPrefix(prefix, key+"/") {
			return true
		}
	}
	return false
}

// AddProcessing is the exported wrapper for addProcessing (used by tests).
func (s *Server) AddProcessing(userID, prefix string) { s.addProcessing(userID, prefix) }

// RemoveProcessing is the exported wrapper for removeProcessing (used by tests).
func (s *Server) RemoveProcessing(userID, prefix string) { s.removeProcessing(userID, prefix) }

func (s *Server) listProcessing(userID string) []string {
	s.procMu.RLock()
	defer s.procMu.RUnlock()
	out := make([]string, 0, len(s.processing[userID]))
	for p := range s.processing[userID] {
		out = append(out, p)
	}
	return out
}
