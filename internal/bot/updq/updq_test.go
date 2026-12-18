package updq

import (
	"context"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func msgUpdate(chatID int64, seq int) tgbotapi.Update {
	return tgbotapi.Update{UpdateID: seq, Message: &tgbotapi.Message{Chat: &tgbotapi.Chat{ID: chatID}}}
}

func TestDispatcher_PreservesPerChatOrderAndRecoversPanics(t *testing.T) {
	var mu sync.Mutex
	seen := map[int64][]int{}
	d := New("test", 4, 2, func(u tgbotapi.Update) {
		if u.UpdateID == -1 {
			panic("boom")
		}
		mu.Lock()
		seen[u.Message.Chat.ID] = append(seen[u.Message.Chat.ID], u.UpdateID)
		mu.Unlock()
	})
	ctx := context.Background()
	d.Dispatch(ctx, msgUpdate(1, -1)) // panics; worker must survive
	for i := 0; i < 200; i++ {
		for chat := int64(1); chat <= 10; chat++ {
			d.Dispatch(ctx, msgUpdate(chat, i))
		}
	}
	d.Close()
	for chat := int64(1); chat <= 10; chat++ {
		got := seen[chat]
		if len(got) != 200 {
			t.Fatalf("chat %d: got %d updates, want 200", chat, len(got))
		}
		for i, v := range got {
			if v != i {
				t.Fatalf("chat %d: out of order at %d: %v", chat, i, got[:i+1])
			}
		}
	}
}
