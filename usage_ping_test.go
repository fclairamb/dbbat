package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
)

type fakeUsageStore struct {
	mu       sync.Mutex
	due      bool
	claims   int
	statuses []string
}

func (f *fakeUsageStore) GetUsageCounts(context.Context) (store.UsageCounts, error) {
	return store.UsageCounts{Users: 1}, nil
}

func (f *fakeUsageStore) GetUsageState(context.Context) (store.UsageState, error) {
	return store.UsageState{Identity: &store.UsageIdentity{InstallUID: "uid"}}, nil
}

func (f *fakeUsageStore) ResolveTaggingCached(context.Context) store.Tagging { return store.Tagging{} }

func (f *fakeUsageStore) ClaimUsagePing(context.Context, time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.claims++
	due := f.due
	f.due = false

	return due, nil
}

func (f *fakeUsageStore) RecordUsageOutcome(_ context.Context, _ time.Time, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.statuses = append(f.statuses, status)

	return nil
}

func TestUsagePingTick(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	code := atomic.Int32{}
	code.Store(http.StatusNoContent)

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(code.Load()))
	}))
	defer receiver.Close()

	fake := &fakeUsageStore{}
	cfg := &config.Config{Usage: config.UsageConfig{URL: receiver.URL}}
	logger := slog.New(slog.DiscardHandler)
	p := newUsagePinger(fake, cfg, receiver.Client(), logger, time.Hour)

	ctx := context.Background()

	// Not due: nothing sent, nothing recorded.
	p.tick(ctx)
	assert.Zero(t, hits.Load())
	assert.Empty(t, fake.statuses)

	// Due: one POST, outcome recorded.
	fake.due = true
	p.tick(ctx)
	assert.Equal(t, int32(1), hits.Load())
	require.Equal(t, []string{"ok"}, fake.statuses)

	// The claim moved the schedule: the next tick sends nothing.
	p.tick(ctx)
	assert.Equal(t, int32(1), hits.Load())

	// A refusal is recorded as a class, and not retried.
	code.Store(http.StatusTooManyRequests)
	fake.due = true
	p.tick(ctx)
	p.tick(ctx)
	assert.Equal(t, int32(2), hits.Load())
	assert.Equal(t, []string{"ok", "error: HTTP 429"}, fake.statuses)
}

func TestUsagePingShutdownNil(t *testing.T) {
	t.Parallel()

	var p *usagePinger
	assert.NoError(t, p.Shutdown(context.Background()))
}
