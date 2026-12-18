package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/config"
)

const (
	// One send per tick keeps delivery under Telegram's rate limit.
	broadcastSendInterval = 120 * time.Millisecond
	// How many candidates one query fetches, then drained one per tick.
	broadcastBatchSize = 50
	// Idle polling backoff for the candidate query.
	broadcastMinPollDelay = 1 * time.Second
	broadcastMaxPollDelay = 60 * time.Second
	// How often elapsed per-chat cooldowns are swept out of the map.
	broadcastCooldownEvictEvery = 5 * time.Minute
	// A delivery that fails transiently this many times is given up (recorded as done) so it cannot
	// be retried forever.
	broadcastMaxAttempts = 5
	// First retry delay after a transient failure; doubles per attempt.
	broadcastRetryBaseDelay = 30 * time.Second
	// Plain text messages may be up to 4096 characters; media captions up to 1024.
	broadcastTextMaxRunes    = 4000
	broadcastCaptionMaxRunes = 1000
)

type broadcastKey struct {
	broadcastID string
	chatID      int64
}

// RunBroadcastFanoutWorker delivers published broadcasts to all rider Telegram users (users.role='rider'),
// idempotent via broadcast_telegram_deliveries.
func RunBroadcastFanoutWorker(ctx context.Context, db *sql.DB, riderBot *tgbotapi.BotAPI, _ *config.Config) {
	if db == nil || riderBot == nil {
		return
	}
	// Conservative base rate: ~10 msg/s. On 429, pause according to retry_after.
	tick := time.NewTicker(broadcastSendInterval)
	defer tick.Stop()

	var globalNext time.Time
	perChatNext := make(map[int64]time.Time)

	// The candidate query is a broadcast_posts x users anti-join. Running it on
	// every 120ms tick cost ~720k scans/day with nothing published, and made
	// delivering to N riders re-run it N times. Instead: fetch a batch, drain it
	// one send per tick, and when there is nothing to send back off the polling
	// interval so an idle system is nearly silent.
	var queue []broadcastCandidate
	// Sent successfully but the delivered row could not be written yet. They are excluded from sending
	// (a re-send would duplicate the message) and the write is retried every tick until it succeeds.
	unmarked := make(map[broadcastKey]struct{})
	var nextPoll time.Time
	pollDelay := broadcastMinPollDelay
	lastEvict := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			now := time.Now()
			if globalNext.After(now) {
				continue
			}

			// Bounded memory: drop per-chat cooldowns that have already elapsed.
			if now.Sub(lastEvict) >= broadcastCooldownEvictEvery {
				for chatID, until := range perChatNext {
					if !until.After(now) {
						delete(perChatNext, chatID)
					}
				}
				lastEvict = now
			}

			if len(unmarked) > 0 {
				for k := range unmarked {
					if err := markBroadcastDelivered(ctx, db, k.broadcastID, k.chatID); err != nil {
						log.Printf("broadcast fanout: mark delivered retry broadcast_id=%s chat_id=%d: %v", k.broadcastID, k.chatID, err)
						continue
					}
					delete(unmarked, k)
				}
				if len(unmarked) > 0 {
					// The DB is failing; do not send more messages we may be unable to record.
					continue
				}
			}

			if len(queue) == 0 {
				if now.Before(nextPoll) {
					continue
				}
				cands, err := pickBroadcastCandidates(ctx, db, broadcastBatchSize)
				if err != nil {
					if err != sql.ErrNoRows {
						log.Printf("broadcast fanout: pick: %v", err)
					}
					nextPoll = now.Add(pollDelay)
					continue
				}
				if len(cands) == 0 {
					// Nothing pending: back off so an idle worker stops hammering the DB.
					if pollDelay *= 2; pollDelay > broadcastMaxPollDelay {
						pollDelay = broadcastMaxPollDelay
					}
					nextPoll = now.Add(pollDelay)
					continue
				}
				pollDelay = broadcastMinPollDelay
				queue = cands
			}

			var chosen *broadcastCandidate
			for i := range queue {
				ch := queue[i].ChatID
				if ch == 0 {
					continue
				}
				if next, ok := perChatNext[ch]; ok && next.After(now) {
					continue
				}
				if strings.TrimSpace(queue[i].BroadcastID) == "" {
					continue
				}
				hasBody := strings.TrimSpace(queue[i].Body) != ""
				hasMedia := queue[i].MediaURL.Valid && strings.TrimSpace(queue[i].MediaURL.String) != ""
				if !hasBody && !hasMedia {
					continue
				}
				chosen = &queue[i]
				queue = append(queue[:i], queue[i+1:]...)
				break
			}
			if chosen == nil {
				// Every queued candidate is unusable or cooling down; refetch later.
				queue = nil
				nextPoll = now.Add(broadcastMinPollDelay)
				continue
			}

			if err := sendBroadcastCandidate(riderBot, *chosen); err != nil {
				if retryAfter := telegramRetryAfterSeconds(err); retryAfter > 0 {
					wait := time.Duration(retryAfter)*time.Second + 250*time.Millisecond
					next := time.Now().Add(wait)
					globalNext = next
					perChatNext[chosen.ChatID] = next
					log.Printf("broadcast fanout: 429 retry_after=%ds broadcast_id=%s chat_id=%d", retryAfter, chosen.BroadcastID, chosen.ChatID)
					continue
				}
				if isTelegramDeliveryPermanentErr(err) {
					markBroadcastDeliverySkipped(ctx, db, chosen.BroadcastID, chosen.ChatID)
					markUserTelegramBlocked(ctx, db, chosen.ChatID)
					log.Printf("broadcast fanout: skip unreachable chat_id=%d broadcast_id=%s: %v", chosen.ChatID, chosen.BroadcastID, err)
					continue
				}
				// Transient error: count the attempt and schedule the retry in the DB, so the candidate
				// query skips this row until then and other deliveries keep flowing. After
				// broadcastMaxAttempts the delivery is given up.
				perChatNext[chosen.ChatID] = time.Now().Add(10 * time.Second)
				attempts, aerr := recordBroadcastAttemptFailure(ctx, db, chosen.BroadcastID, chosen.ChatID, err)
				if aerr != nil {
					log.Printf("broadcast fanout: record attempt broadcast_id=%s chat_id=%d: %v", chosen.BroadcastID, chosen.ChatID, aerr)
				}
				if attempts >= broadcastMaxAttempts {
					markBroadcastDeliverySkipped(ctx, db, chosen.BroadcastID, chosen.ChatID)
					log.Printf("broadcast fanout: giving up after %d attempts broadcast_id=%s chat_id=%d: %v", attempts, chosen.BroadcastID, chosen.ChatID, err)
					continue
				}
				log.Printf("broadcast fanout: send broadcast_id=%s chat_id=%d attempt=%d: %v", chosen.BroadcastID, chosen.ChatID, attempts, err)
				continue
			}

			// Mark delivered (idempotent primary key). If this write fails the message was still sent:
			// remember it so it is never re-sent, and retry the write on the next ticks.
			if err := markBroadcastDelivered(ctx, db, chosen.BroadcastID, chosen.ChatID); err != nil {
				log.Printf("broadcast fanout: mark delivered broadcast_id=%s chat_id=%d (will retry): %v", chosen.BroadcastID, chosen.ChatID, err)
				unmarked[broadcastKey{chosen.BroadcastID, chosen.ChatID}] = struct{}{}
			}
		}
	}
}

type broadcastCandidate struct {
	BroadcastID string
	ChatID      int64
	Title       sql.NullString
	Body        string
	MediaURL    sql.NullString
	MediaType   sql.NullString
}

func pickBroadcastCandidates(ctx context.Context, db *sql.DB, limit int) ([]broadcastCandidate, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if limit <= 0 {
		limit = 1
	}
	rows, err := db.QueryContext(ctx, `
		WITH candidates AS (
			SELECT b.id AS broadcast_id, u.telegram_id AS chat_id
			FROM broadcast_posts b
			JOIN users u ON u.role = 'rider' AND u.telegram_id != 0
			       AND COALESCE(u.telegram_bot_blocked, 0) = 0
			LEFT JOIN broadcast_telegram_deliveries d
			       ON d.broadcast_id = b.id AND d.chat_id = u.telegram_id
			LEFT JOIN broadcast_telegram_attempts a
			       ON a.broadcast_id = b.id AND a.chat_id = u.telegram_id
			WHERE b.status = 'published'
			  AND (
			    COALESCE(TRIM(b.body), '') != ''
			    OR COALESCE(TRIM(b.cloudinary_secure_url), '') != ''
			  )
			  AND COALESCE(b.audience, 'all_riders') = 'all_riders'
			  AND d.broadcast_id IS NULL
			  -- Rows in retry cooldown are skipped so they cannot pin the newest-first batch.
			  AND (a.broadcast_id IS NULL OR datetime(a.next_attempt_at) <= datetime('now'))
			  -- Only deliver posts published at/after the rider joined. Without this
			  -- a brand-new rider is fan-outed the entire historical backlog on
			  -- their first poll (200 old posts = 200 messages in ~25s). Users with
			  -- no created_at fall back to the old "receive everything" behavior.
			  AND datetime(b.created_at) >= datetime(COALESCE(u.created_at, '1970-01-01 00:00:00'))
			ORDER BY datetime(b.created_at) DESC, b.id DESC, u.id ASC
			LIMIT ?1
		)
		SELECT c.broadcast_id,
		       c.chat_id,
		       b.title,
		       b.body,
		       b.cloudinary_secure_url,
		       b.media_type
		FROM candidates c
		JOIN broadcast_posts b ON b.id = c.broadcast_id
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []broadcastCandidate
	for rows.Next() {
		var c broadcastCandidate
		if err := rows.Scan(&c.BroadcastID, &c.ChatID, &c.Title, &c.Body, &c.MediaURL, &c.MediaType); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func sendBroadcastCandidate(bot *tgbotapi.BotAPI, c broadcastCandidate) error {
	if bot == nil || c.ChatID == 0 {
		return nil
	}
	body := strings.TrimSpace(c.Body)
	if strings.TrimSpace(c.BroadcastID) == "" {
		return nil
	}
	hasMedia := c.MediaURL.Valid && strings.TrimSpace(c.MediaURL.String) != ""
	if body == "" && !hasMedia {
		return nil
	}

	// Telegram caption limit is 1024 (media only); plain text messages allow 4096.
	caption := truncateRunes(body, broadcastCaptionMaxRunes)

	mt := strings.ToLower(strings.TrimSpace(c.MediaType.String))
	if hasMedia && mt == "image" {
		msg := tgbotapi.NewPhoto(c.ChatID, tgbotapi.FileURL(strings.TrimSpace(c.MediaURL.String)))
		if caption != "" {
			msg.Caption = caption
		}
		_, err := bot.Send(msg)
		return err
	}
	if hasMedia && mt == "video" {
		msg := tgbotapi.NewVideo(c.ChatID, tgbotapi.FileURL(strings.TrimSpace(c.MediaURL.String)))
		if caption != "" {
			msg.Caption = caption
		}
		_, err := bot.Send(msg)
		return err
	}
	text := body
	if c.Title.Valid && strings.TrimSpace(c.Title.String) != "" {
		text = strings.TrimSpace(c.Title.String) + "\n\n" + body
	}
	text = truncateRunes(text, broadcastTextMaxRunes)
	_, err := bot.Send(tgbotapi.NewMessage(c.ChatID, text))
	return err
}

var retryAfterRe = regexp.MustCompile(`(?i)\bretry after (\d+)\b`)

// markBroadcastDelivered records a successful send (idempotent on the primary key).
func markBroadcastDelivered(ctx context.Context, db *sql.DB, broadcastID string, chatID int64) error {
	_, err := db.ExecContext(ctx, `
		INSERT OR IGNORE INTO broadcast_telegram_deliveries (broadcast_id, chat_id, delivered_at)
		VALUES (?1, ?2, datetime('now'))`, broadcastID, chatID)
	return err
}

// recordBroadcastAttemptFailure increments the attempt counter for one delivery, stores the error and
// schedules the next attempt with exponential backoff. Returns the attempt count after this failure.
func recordBroadcastAttemptFailure(ctx context.Context, db *sql.DB, broadcastID string, chatID int64, sendErr error) (int, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	var prev int
	err := db.QueryRowContext(ctx, `SELECT attempts FROM broadcast_telegram_attempts WHERE broadcast_id = ?1 AND chat_id = ?2`,
		broadcastID, chatID).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	attempts := prev + 1
	delay := broadcastRetryBaseDelay << uint(attempts-1)
	if delay > time.Hour {
		delay = time.Hour
	}
	msg := truncateRunes(sendErr.Error(), 500)
	modifier := fmt.Sprintf("+%d seconds", int(delay.Seconds()))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO broadcast_telegram_attempts (broadcast_id, chat_id, attempts, last_error, next_attempt_at, updated_at)
		VALUES (?1, ?2, ?3, ?4, datetime('now', ?5), datetime('now'))
		ON CONFLICT(broadcast_id, chat_id) DO UPDATE SET
			attempts = excluded.attempts,
			last_error = excluded.last_error,
			next_attempt_at = excluded.next_attempt_at,
			updated_at = excluded.updated_at`,
		broadcastID, chatID, attempts, msg, modifier); err != nil {
		return attempts, err
	}
	return attempts, nil
}

func markBroadcastDeliverySkipped(ctx context.Context, db *sql.DB, broadcastID string, chatID int64) {
	if db == nil || strings.TrimSpace(broadcastID) == "" || chatID == 0 {
		return
	}
	_, _ = db.ExecContext(ctx, `
		INSERT OR IGNORE INTO broadcast_telegram_deliveries (broadcast_id, chat_id, delivered_at)
		VALUES (?1, ?2, datetime('now'))`, broadcastID, chatID)
}

func markUserTelegramBlocked(ctx context.Context, db *sql.DB, chatID int64) {
	if db == nil || chatID == 0 {
		return
	}
	_, _ = db.ExecContext(ctx, `
		UPDATE users SET telegram_bot_blocked = 1 WHERE telegram_id = ?1`, chatID)
}

// isTelegramDeliveryPermanentErr reports Telegram send failures that will not
// succeed on retry (blocked bot, deactivated account, missing chat).
func isTelegramDeliveryPermanentErr(err error) bool {
	if err == nil {
		return false
	}
	// tgbotapi returns *tgbotapi.Error (pointer); match both pointer and value so
	// the typed 403 check actually fires instead of always falling through to the
	// substring match.
	var tgErrPtr *tgbotapi.Error
	if errors.As(err, &tgErrPtr) && tgErrPtr != nil && tgErrPtr.Code == 403 {
		return true
	}
	var tgErrVal tgbotapi.Error
	if errors.As(err, &tgErrVal) && tgErrVal.Code == 403 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "bot was blocked by the user") ||
		strings.Contains(msg, "user is deactivated") ||
		strings.Contains(msg, "chat not found") ||
		strings.Contains(msg, "forbidden")
}

func telegramRetryAfterSeconds(err error) int {
	if err == nil {
		return 0
	}
	// Prefer typed telegram-bot-api error when available (returned as a pointer).
	var tgErrPtr *tgbotapi.Error
	if errors.As(err, &tgErrPtr) && tgErrPtr != nil {
		if tgErrPtr.ResponseParameters.RetryAfter > 0 {
			return tgErrPtr.ResponseParameters.RetryAfter
		}
	}
	var tgErr tgbotapi.Error
	if errors.As(err, &tgErr) {
		if tgErr.ResponseParameters.RetryAfter > 0 {
			return tgErr.ResponseParameters.RetryAfter
		}
	}
	// Fallback: parse message ("Too Many Requests: retry after X").
	m := retryAfterRe.FindStringSubmatch(err.Error())
	if len(m) == 2 {
		if n, e := strconv.Atoi(strings.TrimSpace(m[1])); e == nil && n > 0 {
			return n
		}
	}
	return 0
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max])) + "…"
}
