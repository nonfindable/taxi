package updq

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// pollRetryDelay is the pause after a failed getUpdates call.
const pollRetryDelay = 3 * time.Second

// Poll long-polls getUpdates for bot and delivers updates on the returned
// channel until ctx is cancelled; the channel is then closed.
//
// It replaces tgbotapi's GetUpdatesChan, whose error log ("Conflict: terminated
// by other getUpdates request") does not say WHICH bot failed. With three bots
// in one process that made a 409 undiagnosable. Here every error is prefixed
// with the bot's name and @username, and a 409 is called out explicitly: it
// means some other process is polling the same token.
func Poll(ctx context.Context, bot *tgbotapi.BotAPI, cfg tgbotapi.UpdateConfig, name string) <-chan tgbotapi.Update {
	ch := make(chan tgbotapi.Update, 100)
	go func() {
		defer close(ch)
		for {
			if ctx.Err() != nil {
				return
			}
			updates, err := bot.GetUpdates(cfg)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if isConflict(err) {
					log.Printf("%s @%s: getUpdates 409 conflict: another process is polling this bot token (old deploy still running, a second service, or a local run); retrying in %s",
						name, bot.Self.UserName, pollRetryDelay)
				} else {
					log.Printf("%s @%s: getUpdates failed: %v; retrying in %s", name, bot.Self.UserName, err, pollRetryDelay)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(pollRetryDelay):
				}
				continue
			}
			for _, update := range updates {
				if update.UpdateID < cfg.Offset {
					continue
				}
				cfg.Offset = update.UpdateID + 1
				select {
				case ch <- update:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ch
}

func isConflict(err error) bool {
	var p *tgbotapi.Error
	if errors.As(err, &p) {
		return p.Code == http.StatusConflict
	}
	var v tgbotapi.Error
	if errors.As(err, &v) {
		return v.Code == http.StatusConflict
	}
	return false
}
