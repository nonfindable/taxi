package rider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"taxi-mvp/internal/config"
)

// The rider may be told "sent" only when the confirmation was stored.
func TestConfirmRequest_ReportsFailure(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		confirmed     int
		wantFailure   bool
	}{
		{"stored", "", 0, false},
		{"repeated tap", "", 1, false},
		{"database error", `CREATE TRIGGER f BEFORE UPDATE ON ride_requests BEGIN SELECT RAISE(ABORT, 'simulated'); END`, 0, true},
		{"not updated", `CREATE TRIGGER f BEFORE UPDATE ON ride_requests BEGIN SELECT RAISE(IGNORE); END`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDestinationLockDB(t, tc.confirmed)
			if tc.trigger != "" {
				if _, err := db.Exec(tc.trigger); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var texts []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if text := r.FormValue("text"); text != "" {
					mu.Lock()
					texts = append(texts, text)
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":100}}}`))
			}))
			defer srv.Close()
			bot := &tgbotapi.BotAPI{Token: "test", Client: srv.Client()}
			bot.SetAPIEndpoint(srv.URL + "/bot%s/%s")

			handleRequestConfirmCallback(bot, db, &config.Config{}, &tgbotapi.CallbackQuery{
				ID: "q", Data: cbReqConfirm + "r1",
				From:    &tgbotapi.User{ID: 100},
				Message: &tgbotapi.Message{Chat: &tgbotapi.Chat{ID: 100}},
			}, nil)

			all := strings.Join(texts, "|")
			if failed, sent := strings.Contains(all, riderConfirmFailedMsg), strings.Contains(all, "✅ Сўров кетди"); failed != tc.wantFailure || sent == tc.wantFailure {
				t.Fatalf("messages=%q, want failure=%v", all, tc.wantFailure)
			}
		})
	}
}
