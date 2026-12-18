// Package updq dispatches Telegram updates to a fixed pool of workers while preserving per-chat order.
//
// A bot that handles updates one at a time on the polling goroutine lets one slow handler (a Telegram
// file download, a slow DB write, a send that waits out a timeout) stall every other user of that bot.
// Updates are routed to a worker by hashing the chat/user id, so updates of one chat are still handled
// strictly in order (multi-step flows rely on that) while different chats proceed in parallel.
package updq

import (
	"context"
	"sync"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/safe"
)

// Dispatcher fans updates out to per-key ordered workers with bounded queues.
type Dispatcher struct {
	name   string
	queues []chan tgbotapi.Update
	handle func(tgbotapi.Update)
	wg     sync.WaitGroup
	once   sync.Once
}

// New starts workers goroutines, each with a queue of queueSize updates. handle is called on a worker
// goroutine; a panic in it is recovered and logged, and the worker keeps serving its queue.
func New(name string, workers, queueSize int, handle func(tgbotapi.Update)) *Dispatcher {
	if workers < 1 {
		workers = 1
	}
	if queueSize < 1 {
		queueSize = 1
	}
	d := &Dispatcher{name: name, handle: handle, queues: make([]chan tgbotapi.Update, workers)}
	for i := range d.queues {
		q := make(chan tgbotapi.Update, queueSize)
		d.queues[i] = q
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			for u := range q {
				safe.Run(d.name, func() { d.handle(u) })
			}
		}()
	}
	return d
}

// Dispatch enqueues u on the worker owning its chat. When that worker's queue is full it blocks
// (backpressure to the poller rather than dropping updates or growing without bound) until there is
// room or ctx is done. Reports whether the update was enqueued. Must not be called after Close.
func (d *Dispatcher) Dispatch(ctx context.Context, u tgbotapi.Update) bool {
	q := d.queues[d.index(Key(u))]
	select {
	case q <- u:
		return true
	case <-ctx.Done():
		return false
	}
}

// Close stops accepting updates and waits for the workers to finish what is already queued.
func (d *Dispatcher) Close() {
	d.once.Do(func() {
		for _, q := range d.queues {
			close(q)
		}
	})
	d.wg.Wait()
}

func (d *Dispatcher) index(key int64) int {
	k := uint64(key)
	// Mix the bits so sequential ids spread evenly (Fibonacci hashing).
	k *= 0x9E3779B97F4A7C15
	return int((k >> 32) % uint64(len(d.queues)))
}

// Key returns the ordering key of an update: the chat id (for private chats this equals the user id),
// falling back to the sender's user id. Updates without either share key 0.
func Key(u tgbotapi.Update) int64 {
	switch {
	case u.Message != nil && u.Message.Chat != nil:
		return u.Message.Chat.ID
	case u.EditedMessage != nil && u.EditedMessage.Chat != nil:
		return u.EditedMessage.Chat.ID
	case u.CallbackQuery != nil:
		if u.CallbackQuery.Message != nil && u.CallbackQuery.Message.Chat != nil {
			return u.CallbackQuery.Message.Chat.ID
		}
		if u.CallbackQuery.From != nil {
			return u.CallbackQuery.From.ID
		}
	case u.MyChatMember != nil:
		return u.MyChatMember.Chat.ID
	case u.ChannelPost != nil && u.ChannelPost.Chat != nil:
		return u.ChannelPost.Chat.ID
	case u.InlineQuery != nil && u.InlineQuery.From != nil:
		return u.InlineQuery.From.ID
	}
	return 0
}
