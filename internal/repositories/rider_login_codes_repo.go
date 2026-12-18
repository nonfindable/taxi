package repositories

import (
	"context"
	"database/sql"
	"errors"
)

// ErrRiderLoginCodeNotFound is returned when no active code row matches.
var ErrRiderLoginCodeNotFound = errors.New("rider_login_codes: no active code")

// RiderLoginCode is one row of rider_login_codes.
//
// CodeHash is the hex-encoded sha256 of (Salt + plaintext code). The
// plaintext code itself is NEVER stored or logged.
type RiderLoginCode struct {
	ID        int64
	Phone     string
	CodeHash  string
	Salt      string
	ExpiresAt int64
	Attempts  int
	Consumed  bool
	CreatedAt int64
}

// RiderLoginCodesRepo persists 6-digit OTP codes used by the rider Telegram
// bot login flow. All queries assume phone is already normalized to E.164
// (caller's responsibility — the service layer enforces this).
type RiderLoginCodesRepo struct {
	db *sql.DB
}

// NewRiderLoginCodesRepo returns a new repo.
func NewRiderLoginCodesRepo(db *sql.DB) *RiderLoginCodesRepo {
	return &RiderLoginCodesRepo{db: db}
}

// Insert stores a new code row. expiresAt is unix seconds.
// Returns the row id of the inserted row.
func (r *RiderLoginCodesRepo) Insert(ctx context.Context, phone, codeHash, salt string, expiresAt int64) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO rider_login_codes (phone, code_hash, salt, expires_at)
		VALUES (?1, ?2, ?3, ?4)`,
		phone, codeHash, salt, expiresAt)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// GetLatestActiveByPhone returns the most recent unconsumed, unexpired row.
// Returns ErrRiderLoginCodeNotFound if none.
func (r *RiderLoginCodesRepo) GetLatestActiveByPhone(ctx context.Context, phone string, nowUnix int64) (*RiderLoginCode, error) {
	var row RiderLoginCode
	var consumedInt int
	err := r.db.QueryRowContext(ctx, `
		SELECT id, phone, code_hash, salt, expires_at, attempts, consumed, created_at
		FROM rider_login_codes
		WHERE phone = ?1 AND consumed = 0 AND expires_at > ?2
		ORDER BY id DESC
		LIMIT 1`,
		phone, nowUnix).Scan(&row.ID, &row.Phone, &row.CodeHash, &row.Salt, &row.ExpiresAt, &row.Attempts, &consumedInt, &row.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrRiderLoginCodeNotFound
	}
	if err != nil {
		return nil, err
	}
	row.Consumed = consumedInt != 0
	return &row, nil
}

// InsertIfAllowed stores a new code row only if the per-phone throttles still
// allow it, evaluated inside the same INSERT statement so concurrent requests
// cannot all pass a separate check-then-insert. A throttle is disabled when its
// parameter is <= 0:
//
//   - cooldownSince: reject if any row for phone has created_at > cooldownSince.
//   - hourlySince/hourlyMax: reject if hourlyMax rows already exist with
//     created_at >= hourlySince.
//
// created_at is set to nowUnix (the caller's clock) so the throttle windows and
// the stored timestamps agree. Returns (id, true) on insert, (0, false) when a
// throttle blocked it.
func (r *RiderLoginCodesRepo) InsertIfAllowed(ctx context.Context, phone, codeHash, salt string, expiresAt, nowUnix, cooldownSince, hourlySince int64, hourlyMax int) (int64, bool, error) {
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO rider_login_codes (phone, code_hash, salt, expires_at, created_at)
		SELECT ?1, ?2, ?3, ?4, ?5
		WHERE (?6 <= 0 OR NOT EXISTS (
				SELECT 1 FROM rider_login_codes WHERE phone = ?1 AND created_at > ?6))
		  AND (?8 <= 0 OR (
				SELECT COUNT(*) FROM rider_login_codes WHERE phone = ?1 AND created_at >= ?7) < ?8)`,
		phone, codeHash, salt, expiresAt, nowUnix, cooldownSince, hourlySince, hourlyMax)
	if err != nil {
		return 0, false, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return 0, false, nil
	}
	id, _ := res.LastInsertId()
	return id, true, nil
}

// InvalidateOtherActiveForPhone consumes every live row for phone except keepID,
// so only the newest code can be redeemed.
func (r *RiderLoginCodesRepo) InvalidateOtherActiveForPhone(ctx context.Context, phone string, keepID int64) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes SET consumed = 1 WHERE phone = ?1 AND consumed = 0 AND id <> ?2`, phone, keepID)
	return err
}

// RecordFailedAttempt increments attempts and, in the same statement, consumes
// the row once attempts reaches maxAttempts. Doing both in one UPDATE means N
// concurrent wrong guesses each count, so the lockout cannot be out-raced.
// Returns the attempts value after this failure (best-effort read-back).
func (r *RiderLoginCodesRepo) RecordFailedAttempt(ctx context.Context, id int64, maxAttempts int) (int, error) {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes
		SET attempts = attempts + 1,
		    consumed = CASE WHEN attempts + 1 >= ?2 THEN 1 ELSE consumed END
		WHERE id = ?1`, id, maxAttempts); err != nil {
		return 0, err
	}
	var n int
	if err := r.db.QueryRowContext(ctx,
		`SELECT attempts FROM rider_login_codes WHERE id = ?1`, id).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// ConsumeIfValid redeems a code atomically: the row is consumed only if it is
// still unconsumed, unexpired, under the attempt limit and its hash matches.
// true means THIS caller won the code; a concurrent duplicate correct guess or
// a lockout that landed first yields false.
func (r *RiderLoginCodesRepo) ConsumeIfValid(ctx context.Context, id int64, codeHash string, maxAttempts int, nowUnix int64) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes SET consumed = 1
		WHERE id = ?1 AND consumed = 0 AND attempts < ?2 AND code_hash = ?3 AND expires_at > ?4`,
		id, maxAttempts, codeHash, nowUnix)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// IncAttempts atomically increments the attempts counter and returns the new value.
func (r *RiderLoginCodesRepo) IncAttempts(ctx context.Context, id int64) (int, error) {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes SET attempts = attempts + 1 WHERE id = ?1`, id); err != nil {
		return 0, err
	}
	var n int
	if err := r.db.QueryRowContext(ctx,
		`SELECT attempts FROM rider_login_codes WHERE id = ?1`, id).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// MarkConsumed sets consumed = 1 so the code cannot be reused.
func (r *RiderLoginCodesRepo) MarkConsumed(ctx context.Context, id int64) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes SET consumed = 1 WHERE id = ?1`, id)
	return err
}

// PurgeExpired deletes rows older than cutoffUnix. Safe to call periodically.
func (r *RiderLoginCodesRepo) PurgeExpired(ctx context.Context, cutoffUnix int64) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		DELETE FROM rider_login_codes WHERE expires_at < ?1`, cutoffUnix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// LastCreatedAtForPhone returns the created_at unix seconds of the most recent
// code row (consumed or not). Returns 0 if none.
func (r *RiderLoginCodesRepo) LastCreatedAtForPhone(ctx context.Context, phone string) (int64, error) {
	var t sql.NullInt64
	err := r.db.QueryRowContext(ctx, `
		SELECT MAX(created_at) FROM rider_login_codes WHERE phone = ?1`, phone).Scan(&t)
	if err != nil {
		return 0, err
	}
	if !t.Valid {
		return 0, nil
	}
	return t.Int64, nil
}

// CountSinceForPhone returns how many code rows for phone were created at or
// after sinceUnix. Used for the per-hour rate limit.
func (r *RiderLoginCodesRepo) CountSinceForPhone(ctx context.Context, phone string, sinceUnix int64) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rider_login_codes
		WHERE phone = ?1 AND created_at >= ?2`,
		phone, sinceUnix).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// InvalidateActiveForPhone marks all currently-active rows for phone as consumed.
// Used when a new code is issued so the previous code can no longer be used.
func (r *RiderLoginCodesRepo) InvalidateActiveForPhone(ctx context.Context, phone string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE rider_login_codes SET consumed = 1 WHERE phone = ?1 AND consumed = 0`, phone)
	return err
}
