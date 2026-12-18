package services

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBroadcastFanout_RetryCooldownExcludedAndCounted(t *testing.T) {
	db := openMigratedDB(t, "broadcast_attempts")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO users (id, telegram_id, role, created_at) VALUES (1, 501, 'rider', '2000-01-01 00:00:00')`,
		`INSERT INTO users (id, telegram_id, role, created_at) VALUES (2, 502, 'rider', '2000-01-01 00:00:00')`,
		`INSERT INTO broadcast_posts (id, body) VALUES ('b1', 'hello')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	n, err := recordBroadcastAttemptFailure(ctx, db, "b1", 501, errors.New("timeout"))
	if err != nil || n != 1 {
		t.Fatalf("attempt 1: n=%d err=%v", n, err)
	}
	cands, err := pickBroadcastCandidates(ctx, db, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].ChatID != 502 {
		t.Fatalf("candidates = %+v, want only chat 502 (501 is cooling down)", cands)
	}
	n, _ = recordBroadcastAttemptFailure(ctx, db, "b1", 501, errors.New("timeout"))
	if n != 2 {
		t.Fatalf("attempt 2 count = %d", n)
	}
}

func TestTruncate_TextVsCaption(t *testing.T) {
	long := strings.Repeat("a", 3000)
	if got := truncateRunes(long, broadcastTextMaxRunes); got != long {
		t.Fatal("3000-char text message must not be truncated")
	}
	if got := []rune(truncateRunes(long, broadcastCaptionMaxRunes)); len(got) > 1024 {
		t.Fatalf("caption length %d exceeds Telegram limit", len(got))
	}
}
