// Package events turns things that happen into stored events and queued webhook deliveries.
package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"wa-interface/internal/db"
	"wa-interface/internal/secure"
)

// NumberRef identifies the WhatsApp number an event is about.
type NumberRef struct {
	ID    string  `json:"id"`
	Label string  `json:"label"`
	Phone *string `json:"phone"`
}

// Envelope is the JSON body sent to webhooks and returned by GET /v1/events.
type Envelope struct {
	ID        string     `json:"id"`
	Seq       int64      `json:"seq"`
	Type      string     `json:"type"`
	CreatedAt time.Time  `json:"created_at"`
	AccountID string     `json:"account_id"`
	Number    *NumberRef `json:"number,omitempty"`
	Data      any        `json:"data"`
}

type Bus struct {
	db   *db.DB
	log  *slog.Logger
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	// Wake is signalled whenever deliveries may be due.
	Wake chan struct{}
}

func NewBus(d *db.DB, log *slog.Logger) *Bus {
	return &Bus{db: d, log: log, subs: map[chan struct{}]struct{}{}, Wake: make(chan struct{}, 1)}
}

// Publish stores an event for the account and queues webhook deliveries.
func (b *Bus) Publish(ctx context.Context, accountID string, number *NumberRef, typ string, data any) (*Envelope, error) {
	return b.publish(ctx, accountID, number, typ, data, "")
}

// PublishTo stores an event delivered to a single webhook only (used by webhook tests).
func (b *Bus) PublishTo(ctx context.Context, webhookID, accountID string, typ string, data any) (*Envelope, error) {
	return b.publish(ctx, accountID, nil, typ, data, webhookID)
}

func (b *Bus) publish(ctx context.Context, accountID string, number *NumberRef, typ string, data any, onlyWebhook string) (*Envelope, error) {
	seq, err := b.db.NextEventSeq(ctx)
	if err != nil {
		b.log.Error("event seq", "err", err)
		return nil, err
	}
	env := &Envelope{ID: secure.NewID("evt"), Seq: seq, Type: typ, CreatedAt: time.Now().UTC(), AccountID: accountID, Number: number, Data: data}
	payload, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	var numberID *string
	if number != nil {
		numberID = &number.ID
	}
	n, err := b.db.InsertEvent(ctx, &db.Event{ID: env.ID, Seq: seq, AccountID: accountID, NumberID: numberID, Type: typ, Payload: payload, CreatedAt: env.CreatedAt}, onlyWebhook)
	if err != nil {
		b.log.Error("store event", "type", typ, "err", err)
		return nil, err
	}
	b.log.Debug("event", "type", typ, "account", accountID, "deliveries", n)
	if n > 0 {
		select {
		case b.Wake <- struct{}{}:
		default:
		}
	}
	b.mu.Lock()
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	b.mu.Unlock()
	return env, nil
}

// Subscribe returns a channel signalled on every new event (used for long-polling).
func (b *Bus) Subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}
