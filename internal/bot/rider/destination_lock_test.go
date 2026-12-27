package rider

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "modernc.org/sqlite"

	"taxi-mvp/internal/config"
)

func setupDestinationLockDB(t *testing.T, confirmed int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, telegram_id INTEGER)`,
		`CREATE TABLE places (id INTEGER PRIMARY KEY, name TEXT, lat REAL, lng REAL)`,
		`CREATE TABLE ride_requests (id TEXT PRIMARY KEY, rider_user_id INTEGER, pickup_lat REAL, pickup_lng REAL,
			drop_lat REAL, drop_lng REAL, drop_name TEXT, estimated_price INTEGER, status TEXT, expires_at TEXT,
			destination_confirmed INTEGER DEFAULT 0)`,
		`INSERT INTO users VALUES (1, 100)`,
		`INSERT INTO places VALUES (7, 'Other', 41.5, 69.5)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO ride_requests VALUES
		('r1', 1, 41.3, 69.2, 41.4, 69.3, 'Home', 20000, 'PENDING', datetime('now','+60 seconds'), ?1)`, confirmed); err != nil {
		t.Fatal(err)
	}
	return db
}

func fakeTelegram(t *testing.T) *tgbotapi.BotAPI {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":100}}}`))
	}))
	t.Cleanup(srv.Close)
	bot := &tgbotapi.BotAPI{Token: "test", Client: srv.Client()}
	bot.SetAPIEndpoint(srv.URL + "/bot%s/%s")
	return bot
}

func tapButton(t *testing.T, db *sql.DB, data string) (dropLat sql.NullFloat64, confirmed int) {
	t.Helper()
	// Unreachable routing host: the estimate falls back to straight-line distance.
	t.Setenv("OSRM_BASE_URL", "http://127.0.0.1:1")
	handleCallback(fakeTelegram(t), db, &config.Config{StartingFee: 4000, PricePerKm: 1500}, nil, &tgbotapi.CallbackQuery{
		ID: "q", Data: data,
		From:    &tgbotapi.User{ID: 100},
		Message: &tgbotapi.Message{MessageID: 5, Chat: &tgbotapi.Chat{ID: 100}},
	})
	if err := db.QueryRow(`SELECT drop_lat, destination_confirmed FROM ride_requests WHERE id = 'r1'`).Scan(&dropLat, &confirmed); err != nil {
		t.Fatal(err)
	}
	return dropLat, confirmed
}

// Old inline buttons stay tappable after the rider confirms. They must not alter a ride being dispatched.
func TestConfirmedRequest_ChangeButtonDoesNothing(t *testing.T) {
	lat, confirmed := tapButton(t, setupDestinationLockDB(t, 1), cbReqChange+"r1")
	if lat.Float64 != 41.4 || confirmed != 1 {
		t.Fatalf("drop_lat=%v confirmed=%d, want 41.4 and 1", lat, confirmed)
	}
}

func TestConfirmedRequest_PlaceButtonDoesNothing(t *testing.T) {
	lat, confirmed := tapButton(t, setupDestinationLockDB(t, 1), cbDestPlace+"r1:7")
	if lat.Float64 != 41.4 || confirmed != 1 {
		t.Fatalf("drop_lat=%v confirmed=%d, want 41.4 and 1", lat, confirmed)
	}
}

func TestUnconfirmedRequest_ButtonsStillWork(t *testing.T) {
	db := setupDestinationLockDB(t, 0)
	if lat, _ := tapButton(t, db, cbReqChange+"r1"); lat.Valid {
		t.Fatalf("change button should clear the destination, got %v", lat)
	}
	if lat, _ := tapButton(t, db, cbDestPlace+"r1:7"); lat.Float64 != 41.5 {
		t.Fatalf("place button should set the destination, got %v", lat)
	}
}
