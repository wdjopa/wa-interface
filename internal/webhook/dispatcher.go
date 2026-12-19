package webhook

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"wa-interface/internal/db"
	"wa-interface/internal/secure"
)

// Backoff between attempts: 10s, 30s, 2m, 10m, 30m, 1h, 2h, 4h, 8h...
var backoff = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour}

type Dispatcher struct {
	db          *db.DB
	log         *slog.Logger
	client      *http.Client
	wake        <-chan struct{}
	maxAttempts int
	workers     int
}

func NewDispatcher(d *db.DB, log *slog.Logger, client *http.Client, wake <-chan struct{}, maxAttempts int) *Dispatcher {
	return &Dispatcher{db: d, log: log, client: client, wake: wake, maxAttempts: maxAttempts, workers: 16}
}

func (d *Dispatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		d.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.wake:
		}
	}
}

func (d *Dispatcher) drain(ctx context.Context) {
	for ctx.Err() == nil {
		due, err := d.db.ClaimDueDeliveries(ctx, 100)
		if err != nil {
			if ctx.Err() == nil {
				d.log.Error("claim deliveries", "err", err)
			}
			return
		}
		if len(due) == 0 {
			return
		}
		sem := make(chan struct{}, d.workers)
		var wg sync.WaitGroup
		for _, dd := range due {
			wg.Add(1)
			sem <- struct{}{}
			go func(dd *db.DueDelivery) {
				defer wg.Done()
				defer func() { <-sem }()
				d.deliver(ctx, dd)
			}(dd)
		}
		wg.Wait()
	}
}

func (d *Dispatcher) deliver(ctx context.Context, dd *db.DueDelivery) {
	status, err := d.send(ctx, dd)
	if err == nil {
		_ = d.db.FinishDelivery(context.WithoutCancel(ctx), dd.ID, true, status, "", nil)
		return
	}
	attempt := dd.Attempts + 1
	var next *time.Time
	if attempt < d.maxAttempts {
		i := attempt - 1
		if i >= len(backoff) {
			i = len(backoff) - 1
		}
		t := time.Now().Add(backoff[i])
		next = &t
	}
	d.log.Warn("webhook delivery failed", "delivery", dd.ID, "url", dd.URL, "attempt", attempt, "status", status, "err", err, "will_retry", next != nil)
	_ = d.db.FinishDelivery(context.WithoutCancel(ctx), dd.ID, false, status, err.Error(), next)
}

func (d *Dispatcher) send(ctx context.Context, dd *db.DueDelivery) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dd.URL, bytes.NewReader(dd.Payload))
	if err != nil {
		return 0, err
	}
	ts := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wa-interface-webhooks/1.0")
	req.Header.Set("X-WAI-Event", dd.Type)
	req.Header.Set("X-WAI-Event-Id", dd.EventID)
	req.Header.Set("X-WAI-Delivery-Id", dd.ID)
	req.Header.Set("X-WAI-Signature", secure.Sign(dd.Secret, ts, dd.Payload))
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("receiver answered HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
