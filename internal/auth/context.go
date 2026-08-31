package auth

import "context"

type contextKey string

const authContextKey contextKey = "auth_user"

// User is the authenticated user attached to the request context.
type User struct {
	UserID         int64  // internal users.id
	TelegramUserID int64  // Telegram user id from initData
	Role           string // "driver" or "rider"
	// ViewerOnly marks an identity derived from a weak, guessable credential
	// (a bare ?driver_id= / x_driver_id= query on the read-only trip map, honored
	// even when the X-Driver-Id header mode is off). Such a viewer may load the
	// trip map (status, coordinates) but must NOT be shown contact details: the
	// trip UUID travels in links and logs and never expires, so anyone who learns
	// it could otherwise read both parties' phone numbers by asserting the
	// assigned driver's (also guessable) id. Never set for initData/Bearer auth.
	ViewerOnly bool
}

// WithUser returns a context with the given User attached.
func WithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, authContextKey, u)
}

// UserFromContext returns the authenticated User from context, or nil if not set.
func UserFromContext(ctx context.Context) *User {
	v := ctx.Value(authContextKey)
	if v == nil {
		return nil
	}
	u, _ := v.(*User)
	return u
}
