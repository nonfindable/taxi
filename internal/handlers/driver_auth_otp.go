package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/auth"
	"taxi-mvp/internal/services"
)

const (
	driverOTPDigits = 6
	// driverAuthMaxFailedAttempts is how many wrong guesses consume a login code.
	driverAuthMaxFailedAttempts = 5
	// driverAuthMaxCodesPerHour caps codes requested per driver per hour. The 30s
	// cooldown alone allowed ~120 codes/hour to a victim's Telegram (each code is
	// a fresh 5-guess brute-force window); this bounds it like the rider flow.
	driverAuthMaxCodesPerHour  = 5
	errDriverAuthNotRegistered = "DRIVER_NOT_REGISTERED"
	// errDriverAuthNotApproved distinguishes "registered but pending approval"
	// from "unknown phone": the app routes the former to a waiting screen, the
	// latter to the Telegram registration bot.
	errDriverAuthNotApproved  = "DRIVER_NOT_APPROVED"
	errDriverAuthInvalidCode  = "INVALID_CODE"
	errDriverAuthRateLimited  = "RATE_LIMITED"
	errDriverAuthNoTelegram   = "NO_TELEGRAM"
	errDriverAuthTelegramFail = "TELEGRAM_SEND_FAILED"
	errDriverAuthInvalidPhone = "INVALID_PHONE"
	errDriverAuthInvalidBody  = "INVALID_BODY"
	errDriverAuthInternal     = "INTERNAL_ERROR"
	errDriverAuthTelegramDown = "TELEGRAM_UNAVAILABLE"
)

func writeAPIError(c *gin.Context, status int, code, message string) {
	if strings.TrimSpace(code) == "" {
		code = errDriverAuthInternal
	}
	if strings.TrimSpace(message) == "" {
		message = "operation failed"
	}
	// Keep backward compatibility: include "error" field in addition to "code".
	c.JSON(status, gin.H{"ok": false, "code": code, "message": message, "error": code})
}

// DriverAuthRequestCodeBody is the JSON body for POST /auth/request-code.
type DriverAuthRequestCodeBody struct {
	Phone string `json:"phone"`
}

// DriverAuthVerifyCodeBody is the JSON body for POST /auth/verify-code.
type DriverAuthVerifyCodeBody struct {
	Phone string `json:"phone"`
	Code  string `json:"code"`
}

// normalizePhoneDigits returns digits-only canonical form for matching (Uzbek mobiles: 9 digits → 998 prefix).
func normalizePhoneDigits(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) == 9 && d[0] == '9' {
		return "998" + d
	}
	return d
}

// isUzbekMobileDigits reports whether normalized digits form a full Uzbek
// mobile number (998 + 9 digits). Anything else is INVALID_PHONE up front, so
// a malformed number cannot masquerade as "driver not registered".
func isUzbekMobileDigits(digits string) bool {
	return len(digits) == 12 && strings.HasPrefix(digits, "998")
}

// maskPhoneDigits keeps only the last 4 digits for logging. Rejected logins are
// logged on every attempt, so an unmasked phone here accumulates a plaintext
// subscriber directory in the log stream. Mirrors the rider flow's maskPhone.
func maskPhoneDigits(digits string) string {
	if len(digits) <= 4 {
		return strings.Repeat("*", len(digits))
	}
	return strings.Repeat("*", len(digits)-4) + digits[len(digits)-4:]
}

type driverLookup struct {
	UserID             int64
	TelegramID         int64
	UserRole           string
	VerificationStatus sql.NullString
	HasDriverRow       bool
}

func lookupDriverByPhoneDigits(ctx context.Context, db *sql.DB, digits string) (*driverLookup, error) {
	if digits == "" {
		return nil, sql.ErrNoRows
	}
	var out driverLookup
	var ver sql.NullString
	// Drivers-first lookup: if a phone exists for both rider+driver, always select the driver row.
	// Also avoids false positives from users rows that have no drivers row.
	err := db.QueryRowContext(ctx, `
		SELECT u.id, u.telegram_id, u.role, d.verification_status
		FROM drivers d
		INNER JOIN users u ON u.id = d.user_id
		WHERE (
			replace(replace(replace(coalesce(u.phone, ''), '+', ''), ' ', ''), '-', '') = ?1
			OR replace(replace(replace(coalesce(d.phone, ''), '+', ''), ' ', ''), '-', '') = ?1
		)
		ORDER BY
			CASE WHEN lower(trim(d.verification_status)) = 'approved' THEN 1 ELSE 0 END DESC,
			u.id DESC
		LIMIT 1`,
		digits).Scan(&out.UserID, &out.TelegramID, &out.UserRole, &ver)
	if err != nil {
		return nil, err
	}
	out.VerificationStatus = ver
	out.HasDriverRow = true
	return &out, nil
}

func isApprovedDriver(l *driverLookup) bool {
	if l == nil {
		return false
	}
	// OTP eligibility should be based on driver approval, not users.role.
	// Some deployments may have users.role out of sync (e.g. role=rider but an approved drivers row exists).
	if l.UserID == 0 || !l.HasDriverRow {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(l.VerificationStatus.String), "approved")
}

// driverOTPStoredPrefix marks a hashed driver_login_codes.code value:
// "s1$<hex salt>$<hex sha256(salt + ':' + code)>". Same construction as the
// rider flow (services.hashCode). Rows written before hashing hold the bare
// 6-digit code; they never parse as hashed and are treated as invalid, which is
// harmless because codes expire after 3 minutes.
const driverOTPStoredPrefix = "s1$"

// hashDriverOTP returns the stored (salted, hashed) form of a driver OTP.
func hashDriverOTP(code string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	salt := hex.EncodeToString(buf)
	return driverOTPStoredPrefix + salt + "$" + driverOTPDigest(salt, code), nil
}

func driverOTPDigest(salt, code string) string {
	h := sha256.New()
	h.Write([]byte(salt))
	h.Write([]byte{':'})
	h.Write([]byte(code))
	return hex.EncodeToString(h.Sum(nil))
}

// driverOTPMatches reports whether codeIn matches the stored value, in constant
// time over the digest. Legacy plaintext rows never match.
func driverOTPMatches(stored, codeIn string) bool {
	rest, ok := strings.CutPrefix(stored, driverOTPStoredPrefix)
	if !ok {
		return false
	}
	salt, digest, ok := strings.Cut(rest, "$")
	if !ok || salt == "" || digest == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(digest), []byte(driverOTPDigest(salt, codeIn))) == 1
}

func generateOTP6() (string, error) {
	// rand.Int is uniform; a modulo of a random uint32 slightly favours low codes.
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// allowDriverLogin applies one login rate limiter; on refusal it writes 429
// RATE_LIMITED with Retry-After and returns false.
func allowDriverLogin(c *gin.Context, l *auth.RateLimiter, key string) bool {
	ok, retry := l.Allow(key)
	if ok {
		return true
	}
	auth.SetRetryAfter(c, retry)
	writeAPIError(c, http.StatusTooManyRequests, errDriverAuthRateLimited, "rate limited")
	return false
}

// telegramSender is implemented by *tgbotapi.BotAPI; narrowed for tests.
type telegramSender interface {
	Send(c tgbotapi.Chattable) (tgbotapi.Message, error)
}

// DriverAuthRequestCode sends a 6-digit OTP via the existing driver Telegram bot.
func DriverAuthRequestCode(db *sql.DB, driverBot telegramSender) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body DriverAuthRequestCodeBody
		if err := c.ShouldBindJSON(&body); err != nil {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidBody, "invalid body")
			return
		}
		digits := normalizePhoneDigits(body.Phone)
		if !isUzbekMobileDigits(digits) {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidPhone, "invalid phone")
			return
		}
		// Per-IP budget before any lookup, so the distinct not-registered /
		// not-approved codes cannot be used to enumerate phones at scale.
		if !allowDriverLogin(c, auth.LoginRequestCodeIPLimiter, c.ClientIP()) {
			return
		}
		ctx := c.Request.Context()
		lookup, err := lookupDriverByPhoneDigits(ctx, db, digits)
		if err == sql.ErrNoRows || !isApprovedDriver(lookup) {
			// One structured reject log line (no OTP/code values).
			role := ""
			verStr := ""
			hasDriver := false
			uid := int64(0)
			if lookup != nil {
				role = strings.TrimSpace(lookup.UserRole)
				if lookup.VerificationStatus.Valid {
					verStr = strings.TrimSpace(lookup.VerificationStatus.String)
				}
				hasDriver = lookup.HasDriverRow
				uid = lookup.UserID
			}
			code := errDriverAuthNotRegistered
			msg := "driver not registered"
			if hasDriver {
				code = errDriverAuthNotApproved
				msg = "driver registration pending approval"
			}
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v selected_user_id=%d role=%s has_driver_row=%v verification_status=%s driver_approved=%v status=%d code=%s",
				maskPhoneDigits(digits), err != sql.ErrNoRows, uid, role, hasDriver, verStr, isApprovedDriver(lookup), http.StatusForbidden, code)
			writeAPIError(c, http.StatusForbidden, code, msg)
			return
		}
		if err != nil {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s detail=%v",
				maskPhoneDigits(digits), false, false, http.StatusInternalServerError, errDriverAuthInternal, err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "lookup failed")
			return
		}
		userID := lookup.UserID
		telegramID := lookup.TelegramID
		if telegramID == 0 {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s",
				maskPhoneDigits(digits), true, true, http.StatusBadRequest, errDriverAuthNoTelegram)
			writeAPIError(c, http.StatusBadRequest, errDriverAuthNoTelegram, "driver has no Telegram linked")
			return
		}
		if driverBot == nil {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s",
				maskPhoneDigits(digits), true, true, http.StatusServiceUnavailable, errDriverAuthTelegramDown)
			writeAPIError(c, http.StatusServiceUnavailable, errDriverAuthTelegramDown, "telegram unavailable")
			return
		}

		var recent int
		if err := db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM driver_login_codes
			WHERE user_id = ? AND created_at > datetime('now', '-30 seconds')`,
			userID).Scan(&recent); err == nil && recent > 0 {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s",
				maskPhoneDigits(digits), true, true, http.StatusTooManyRequests, errDriverAuthRateLimited)
			writeAPIError(c, http.StatusTooManyRequests, errDriverAuthRateLimited, "rate limited")
			return
		}

		// Hourly cap: without it the 30s cooldown still allows ~120 codes/hour to a
		// victim, each opening a fresh brute-force window on the driver session.
		var hourly int
		if err := db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM driver_login_codes
			WHERE user_id = ? AND created_at > datetime('now', '-1 hour')`,
			userID).Scan(&hourly); err == nil && hourly >= driverAuthMaxCodesPerHour {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s hourly=%d",
				maskPhoneDigits(digits), true, true, http.StatusTooManyRequests, errDriverAuthRateLimited, hourly)
			writeAPIError(c, http.StatusTooManyRequests, errDriverAuthRateLimited, "rate limited")
			return
		}

		code, err := generateOTP6()
		if err != nil {
			log.Printf("driver_auth_request_code_reject phone=%s user_found=%v driver_approved=%v status=%d code=%s detail=%v",
				maskPhoneDigits(digits), true, true, http.StatusInternalServerError, errDriverAuthInternal, err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "otp generation failed")
			return
		}

		// Only a salted hash is stored; the plaintext travels solely via Telegram.
		storedCode, err := hashDriverOTP(code)
		if err != nil {
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "otp generation failed")
			return
		}

		// The cooldown and hourly cap are re-checked inside the INSERT so parallel
		// requests cannot all pass the reads above and each mint a code.
		res, err := db.ExecContext(ctx, `
			INSERT INTO driver_login_codes (user_id, code, expires_at)
			SELECT ?1, ?2, datetime('now', '+3 minutes')
			WHERE NOT EXISTS (
					SELECT 1 FROM driver_login_codes
					WHERE user_id = ?1 AND created_at > datetime('now', '-30 seconds'))
			  AND (SELECT COUNT(*) FROM driver_login_codes
					WHERE user_id = ?1 AND created_at > datetime('now', '-1 hour')) < ?3`,
			userID, storedCode, driverAuthMaxCodesPerHour)
		if err != nil {
			log.Printf("driver_auth: request-code storage error: %v", err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "storage failed")
			return
		}
		if n, _ := res.RowsAffected(); n != 1 {
			writeAPIError(c, http.StatusTooManyRequests, errDriverAuthRateLimited, "rate limited")
			return
		}
		id, _ := res.LastInsertId()
		// Retire older live codes only after the new one is stored.
		_, _ = db.ExecContext(ctx, `UPDATE driver_login_codes SET used = 1 WHERE user_id = ? AND used = 0 AND id <> ?`, userID, id)

		msg := tgbotapi.NewMessage(telegramID, fmt.Sprintf("Your YettiQanot login code: %s (expires in 3 minutes)", code))
		if _, err := driverBot.Send(msg); err != nil {
			_, _ = db.ExecContext(ctx, `DELETE FROM driver_login_codes WHERE id = ?`, id)
			writeAPIError(c, http.StatusBadGateway, errDriverAuthTelegramFail, "telegram send failed")
			return
		}

		// Do not log OTP or code value.
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// DriverAuthVerifyCode validates OTP and returns an opaque bearer session token.
func DriverAuthVerifyCode(db *sql.DB, tokens *services.DriverAuthTokenService) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body DriverAuthVerifyCodeBody
		if err := c.ShouldBindJSON(&body); err != nil {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidBody, "invalid body")
			return
		}
		digits := normalizePhoneDigits(body.Phone)
		codeIn := strings.TrimSpace(body.Code)
		if digits == "" || len(codeIn) != driverOTPDigits {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidCode, "invalid code")
			return
		}
		if !allowDriverLogin(c, auth.LoginVerifyIPLimiter, c.ClientIP()) ||
			!allowDriverLogin(c, auth.LoginVerifyPhoneLimiter, "phone:"+digits) {
			return
		}
		ctx := c.Request.Context()
		lookup, err := lookupDriverByPhoneDigits(ctx, db, digits)
		if err == sql.ErrNoRows || !isApprovedDriver(lookup) {
			// Same response as a wrong code: verify-code must not become a
			// registration-status oracle. request-code keeps the distinct
			// DRIVER_NOT_REGISTERED / DRIVER_NOT_APPROVED codes the app routes on,
			// and a phone that cannot request a code can never reach a valid one.
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidCode, "invalid code")
			return
		}
		if err != nil {
			log.Printf("driver_auth: verify-code lookup error: %v", err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "lookup failed")
			return
		}
		userID := lookup.UserID

		var rowID int64
		var stored string
		// failed_attempts is not read back here: the counter is incremented
		// atomically in SQL below rather than round-tripped through Go.
		err = db.QueryRowContext(ctx, `
			SELECT id, code FROM driver_login_codes
			WHERE user_id = ? AND used = 0 AND expires_at > datetime('now')
			ORDER BY id DESC LIMIT 1`,
			userID).Scan(&rowID, &stored)
		if err == sql.ErrNoRows {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidCode, "invalid code")
			return
		}
		if err != nil {
			log.Printf("driver_auth: verify-code code row error: %v", err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "lookup failed")
			return
		}

		if !driverOTPMatches(stored, codeIn) {
			// Increment and consume in one statement. Reading the counter and
			// writing back an absolute value lets N concurrent guesses all read
			// the same value and all write the same +1, so the lockout never
			// trips and the code space can be probed at full concurrency.
			if _, err := db.ExecContext(ctx, `
				UPDATE driver_login_codes
				SET failed_attempts = COALESCE(failed_attempts, 0) + 1,
				    used = CASE WHEN COALESCE(failed_attempts, 0) + 1 >= ? THEN 1 ELSE used END
				WHERE id = ?`,
				driverAuthMaxFailedAttempts, rowID); err != nil {
				log.Printf("driver_auth: record failed attempt row_id=%d: %v", rowID, err)
			}
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidCode, "invalid code")
			return
		}

		// Consume atomically and conditionally: the code is redeemed only if it is
		// still unused, still matches, and the attempt lockout has not tripped.
		// RowsAffected == 1 means THIS request won the code; a concurrent duplicate
		// correct guess, or a 5th wrong guess that locked the code microseconds
		// earlier, yields 0 and is rejected — so no more than one token can ever be
		// issued for a code and the lockout cannot be out-raced.
		consumeRes, err := db.ExecContext(ctx, `
			UPDATE driver_login_codes
			SET used = 1
			WHERE id = ? AND used = 0 AND code = ? AND COALESCE(failed_attempts, 0) < ? AND expires_at > datetime('now')`,
			rowID, stored, driverAuthMaxFailedAttempts)
		if err != nil {
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "update failed")
			return
		}
		if n, _ := consumeRes.RowsAffected(); n != 1 {
			writeAPIError(c, http.StatusBadRequest, errDriverAuthInvalidCode, "invalid code")
			return
		}

		if tokens == nil {
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "token service unavailable")
			return
		}
		issued, err := tokens.Issue(ctx, userID)
		if err != nil || issued == nil {
			log.Printf("driver_auth: verify-code issue token error: %v", err)
			writeAPIError(c, http.StatusInternalServerError, errDriverAuthInternal, "token issue failed")
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":           true,
			"access_token": issued.AccessToken,
			"token_type":   issued.TokenType,
			"expires_in":   issued.ExpiresIn,
			"driver_id":    issued.DriverID,
		})
	}
}
