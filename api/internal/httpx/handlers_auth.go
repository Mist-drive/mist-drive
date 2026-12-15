package httpx

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	fiberauth "github.com/creativeyann17/go-fiber-auth"
	"github.com/gofiber/fiber/v2"
	"github.com/yann/mist-drive/api/internal/quota"
	"github.com/yann/mist-drive/api/internal/users"
)

type loginReq struct {
	Login          string `json:"login"`
	Password       string `json:"password"`
	ClientVersion  string `json:"clientVersion,omitempty"`
	TOTPCode       string `json:"totpCode,omitempty"`
	RememberDevice bool   `json:"rememberDevice,omitempty"`
	Refresh        bool   `json:"refresh,omitempty"` // web: short access token + refresh cookie
}
type loginResp struct {
	Token     string           `json:"token"`
	User      users.PublicUser `json:"user"`
	SessionID string           `json:"sessionId,omitempty"` // refresh session id, when one was started
}

// versionMismatch compares a client version to ours. "dev" on either side
// always matches.
func (s *Server) versionMismatch(client string) bool {
	client, server := strings.TrimPrefix(client, "v"), strings.TrimPrefix(s.Version, "v")
	return server != "dev" && client != "dev" && client != server
}

func (s *Server) outdatedMessage() string {
	return "client outdated: please download version " + s.Version
}

func (s *Server) login(c *fiber.Ctx) error {
	var r loginReq
	if err := c.BodyParser(&r); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "bad body")
	}
	if r.ClientVersion != "" && s.versionMismatch(r.ClientVersion) {
		return fiber.NewError(fiber.StatusBadRequest, s.outdatedMessage())
	}
	// Reject early if this login or source IP is locked out from too
	// many failures.
	if locked, retry := s.loginLocked(r.Login, clientIP(c)); locked {
		s.secWarn("auth: login locked out", "ip", clientIP(c), "login", r.Login, "ua", c.Get("User-Agent"), "retryAfter", retry.Round(time.Second).String())
		c.Set("Retry-After", strconv.Itoa(int(retry.Round(time.Second).Seconds())))
		return fiber.NewError(fiber.StatusTooManyRequests, "too many failed attempts, try again later")
	}
	u, err := s.Users.GetByLogin(r.Login)
	if err != nil {
		// Spend a bcrypt comparison on a dummy hash so unknown-user
		// responses take the same time as wrong-password ones — no
		// timing oracle for username enumeration.
		fiberauth.DummyVerify(r.Password)
		s.loginFail(r.Login, clientIP(c))
		s.secWarn("auth: unknown user", "ip", clientIP(c), "login", r.Login, "ua", c.Get("User-Agent"))
		return fiber.NewError(fiber.StatusUnauthorized, "invalid credentials")
	}
	if !fiberauth.VerifyPassword(u.BcryptPwd, r.Password) {
		s.secWarn("auth: wrong password", "ip", clientIP(c), "login", r.Login, "ua", c.Get("User-Agent"))
		count := s.loginFail(u.Login, clientIP(c))
		if s.Mailer != nil && s.Mailer.Enabled() && count%3 == 0 {
			if admin, err2 := s.Users.GetByLogin(s.Cfg.AdminLogin); err2 == nil && admin.Email != "" {
				ip, ua, login, to := clientIP(c), c.Get("User-Agent"), r.Login, admin.Email
				s.Log.LogAttrs(slog.LevelInfo, "email: sending failed-login alert", "login", login, "ip", ip, "count", count, "to", to)
				go func() {
					if err3 := s.Mailer.SendFailedLogin(to, login, ip, ua, int64(count), time.Now()); err3 != nil {
						s.secWarn("email: SendFailedLogin failed", "err", err3)
					} else {
						s.Log.LogAttrs(slog.LevelInfo, "email: failed-login alert sent", "login", login, "to", to)
					}
				}()
			}
		}
		return fiber.NewError(fiber.StatusUnauthorized, "invalid credentials")
	}
	if u.TOTPEnabled {
		skipTOTP := false
		if cookie := c.Cookies(deviceCookieName); cookie != "" {
			if _, ok := fiberauth.ValidateDeviceCookie(cookie, u.TrustedDevices); ok {
				skipTOTP = true
			} else {
				s.secWarn("auth: invalid device cookie", "ip", clientIP(c), "uid", u.ID, "login", u.Login, "ua", c.Get("User-Agent"))
			}
		}
		if !skipTOTP {
			if r.TOTPCode == "" {
				return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"totp_required": true})
			}
			ok, backupConsumed := verifyTOTP(u, r.TOTPCode)
			if !ok {
				s.loginFail(u.Login, clientIP(c))
				s.secWarn("auth: invalid TOTP code", "ip", clientIP(c), "uid", u.ID, "login", u.Login, "ua", c.Get("User-Agent"))
				return fiber.NewError(fiber.StatusUnauthorized, "invalid TOTP code")
			}
			if backupConsumed {
				s.secWarn("auth: backup code consumed", "ip", clientIP(c), "uid", u.ID, "login", u.Login, "remaining", len(u.TOTPBackupCodes))
				_ = s.Users.Update(u) // persist code removal immediately — avoid replay if server crashes before final write
			}
			if r.RememberDevice {
				s.registerDevice(c, u) // registerDevice calls Update; login record added below
			}
		}
	}
	newIP := fiberauth.IsNewIP(clientIP(c), u.LoginHistory)
	u.AppendLoginRecord(clientIP(c), c.Get("User-Agent"))
	_ = s.Users.Update(u)
	s.loginSucceeded(u.Login)
	if s.Mailer != nil && s.Mailer.Enabled() && newIP && u.Email != "" {
		ip, ua, uid, to := clientIP(c), c.Get("User-Agent"), u.ID, u.Email
		s.Log.LogAttrs(slog.LevelInfo, "email: sending new-IP notification", "uid", uid, "ip", ip, "to", to)
		go func() {
			if err := s.Mailer.SendNewIP(to, ip, ua, time.Now()); err != nil {
				s.secWarn("email: SendNewIP failed", "err", err)
			} else {
				s.Log.LogAttrs(slog.LevelInfo, "email: new-IP notification sent", "uid", uid, "to", to)
			}
		}()
	}

	ttl, sid := s.Cfg.JWTTTL, ""
	if s.refreshEnabled(r.Refresh) {
		if sid, err = s.startRefreshSession(c, u); err != nil {
			return err
		}
		ttl = s.Cfg.AccessTTL
	}
	tok, err := fiberauth.Issue(s.Cfg.JWTSecret, u.ID, []string{string(u.Role)}, u.TokenVersion, ttl)
	if err != nil {
		return s.serverError("auth: issue token", err)
	}
	return c.JSON(loginResp{Token: tok, User: u.Public(), SessionID: sid})
}

// GET /api/login-history
func (s *Server) loginHistory(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "user gone")
	}
	if u.LoginHistory == nil {
		return c.JSON([]users.LoginRecord{})
	}
	return c.JSON(u.LoginHistory)
}

func (s *Server) me(c *fiber.Ctx) error {
	u, err := s.Users.GetByID(UID(c))
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "user gone")
	}
	p := u.Public()
	p.ReservedBytes = s.Reservations.Get(u.ID)
	p.DiskFreeBytes = quota.DiskFree(s.Cfg.DataDir)
	return c.JSON(p)
}

// clientIP returns the best available client IP (see fiberauth.ClientIP).
func clientIP(c *fiber.Ctx) string { return fiberauth.ClientIP(c) }

type updateEmailReq struct {
	Email string `json:"email"`
}

func (s *Server) updateEmail(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "user gone")
	}
	var r updateEmailReq
	if err := c.BodyParser(&r); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "bad body")
	}
	if r.Email != "" && !strings.Contains(r.Email, "@") {
		return fiber.NewError(fiber.StatusBadRequest, "invalid email")
	}
	if s.Users.EmailTaken(r.Email, u.ID) {
		return fiber.NewError(fiber.StatusConflict, "email already in use")
	}
	u.Email = r.Email
	if err := s.Users.Update(u); err != nil {
		return s.serverError("auth: update email", err)
	}
	return c.JSON(u.Public())
}

type changePasswordReq struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
	TOTPCode        string `json:"totpCode,omitempty"`
	Refresh         bool   `json:"refresh,omitempty"`
}

func (s *Server) changePassword(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "user gone")
	}
	var r changePasswordReq
	if err := c.BodyParser(&r); err != nil || r.CurrentPassword == "" || r.NewPassword == "" {
		return fiber.NewError(fiber.StatusBadRequest, "bad body")
	}
	if !fiberauth.VerifyPassword(u.BcryptPwd, r.CurrentPassword) {
		s.secWarn("change-password: wrong current password", "ip", clientIP(c), "uid", u.ID)
		return fiber.NewError(fiber.StatusUnauthorized, "wrong current password")
	}
	if u.TOTPEnabled {
		if r.TOTPCode == "" {
			return fiber.NewError(fiber.StatusBadRequest, "totp_required")
		}
		ok, backupConsumed := verifyTOTP(u, r.TOTPCode)
		if !ok {
			s.secWarn("change-password: invalid TOTP", "ip", clientIP(c), "uid", u.ID)
			return fiber.NewError(fiber.StatusUnauthorized, "invalid TOTP code")
		}
		if backupConsumed {
			_ = s.Users.Update(u)
		}
	}
	hash, err := fiberauth.HashPassword(r.NewPassword)
	if err != nil {
		return s.serverError("auth: hash new password", err)
	}
	u.BcryptPwd = hash
	// A password change must evict whoever else holds a session.
	res, err := s.revokeOtherSessions(c, u, r.Refresh)
	if err != nil {
		return err
	}
	res["ok"] = true
	return c.JSON(res)
}

type logoutAllReq struct {
	Password string `json:"password,omitempty"`
	TOTPCode string `json:"totpCode,omitempty"`
}

func (s *Server) logoutAll(c *fiber.Ctx) error {
	u, err := s.currentUser(c)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "user gone")
	}
	var r logoutAllReq
	_ = c.BodyParser(&r)
	if u.TOTPEnabled {
		if r.TOTPCode == "" {
			return fiber.NewError(fiber.StatusBadRequest, "totp_required")
		}
		ok, backupConsumed := verifyTOTP(u, r.TOTPCode)
		if !ok {
			s.secWarn("logout-all: invalid TOTP", "ip", clientIP(c), "uid", u.ID)
			return fiber.NewError(fiber.StatusUnauthorized, "invalid TOTP code")
		}
		if backupConsumed {
			_ = s.Users.Update(u)
		}
	} else {
		if !fiberauth.VerifyPassword(u.BcryptPwd, r.Password) {
			s.secWarn("logout-all: wrong password", "ip", clientIP(c), "uid", u.ID)
			return fiber.NewError(fiber.StatusUnauthorized, "wrong password")
		}
	}
	u.TokenVersion++
	if err := s.Users.Update(u); err != nil {
		return s.serverError("auth: logout-all", err)
	}
	if s.Sessions != nil {
		_ = s.Sessions.DeleteByUID(u.ID)
	}
	return c.JSON(fiber.Map{"ok": true})
}
