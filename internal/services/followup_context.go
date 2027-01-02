package services

import (
	"context"
	"time"
)

// followUpTimeout bounds the work done after a trip change is committed.
const followUpTimeout = 60 * time.Second

// followUpContext returns a context for work that must still run once a change is
// committed (notifications, closing offers). It keeps ctx's values but not its
// cancellation, so a client disconnecting cannot cut that work short.
func followUpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), followUpTimeout)
}
