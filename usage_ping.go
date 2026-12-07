package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/usage"
	"github.com/fclairamb/dbbat/internal/version"
)

// usagePingCheckInterval is how often a process asks whether the daily ping is
// due. The claim is one conditional UPDATE, so asking often costs nothing and
// keeps the ping close to its schedule across restarts and replicas.
const usagePingCheckInterval = 15 * time.Minute

// goroutineNameUsagePing is what a panic in one turn of the loop is logged under.
const goroutineNameUsagePing = "usage ping"

// usageDocsURL is where an operator reads what the ping sends.
const usageDocsURL = "https://dbbat.com/docs/configuration/usage-ping"

// usagePingStore is what the loop needs from the store. *store.Store
// satisfies it; tests substitute their own.
type usagePingStore interface {
	usage.Source
	ClaimUsagePing(ctx context.Context, interval time.Duration) (bool, error)
	RecordUsageOutcome(ctx context.Context, at time.Time, status string) error
}

// usagePinger sends the anonymous daily usage ping (see internal/usage).
//
// Every replica runs it, and every replica asks the store whether the ping is
// due: the claim moves the schedule forward in the same statement, so exactly
// one of them sends. A failed send is logged at info and not retried: the next
// attempt is a day later.
type usagePinger struct {
	store    usagePingStore
	cfg      *config.Config
	client   *http.Client
	logger   *slog.Logger
	interval time.Duration
	stop     chan struct{}
	stopOnce sync.Once
}

// startUsagePing creates the install identity and starts the loop when the
// ping is on, and logs once either way. It returns nil when the ping is off.
func startUsagePing(ctx context.Context, cfg *config.Config, dataStore *store.Store, logger *slog.Logger) *usagePinger {
	enabled, reason := usage.Enabled(cfg)
	if !enabled {
		logger.InfoContext(ctx, "Anonymous usage ping is off",
			slog.String("reason", reason),
			slog.String("docs", usageDocsURL))

		return nil
	}

	identity, err := dataStore.EnsureUsageIdentity(ctx, version.Version, usage.FirstDelay)
	if err != nil {
		// Never a reason not to start: the ping is a courtesy, not a duty.
		logger.InfoContext(ctx, "Anonymous usage ping not started", slog.Any("error", err))

		return nil
	}

	state, err := dataStore.GetUsageState(ctx)

	attrs := []any{
		slog.String("endpoint", cfg.Usage.URL),
		slog.String("install_uid", identity.InstallUID),
		slog.String("docs", usageDocsURL),
		slog.String("opt_out", config.EnvUsageOptOut+"=true"),
	}
	if err == nil && state.NextPingAt != nil {
		attrs = append(attrs, slog.Time("next_ping_at", *state.NextPingAt))
	}

	logger.InfoContext(ctx, "Anonymous usage ping is on: one report of counts and versions a day, nothing a user typed", attrs...)

	pinger := newUsagePinger(dataStore, cfg, &http.Client{}, logger, usagePingCheckInterval)

	go pinger.run(ctx)

	return pinger
}

// withUsagePing starts the ping and adds it to the shutdown list when it is on.
func withUsagePing(ctx context.Context, cfg *config.Config, dataStore *store.Store, logger *slog.Logger, servers []shutdownable) []shutdownable {
	if pinger := startUsagePing(ctx, cfg, dataStore, logger); pinger != nil {
		return append(servers, pinger)
	}

	return servers
}

func newUsagePinger(s usagePingStore, cfg *config.Config, client *http.Client, logger *slog.Logger, interval time.Duration) *usagePinger {
	return &usagePinger{
		store:    s,
		cfg:      cfg,
		client:   client,
		logger:   logger,
		interval: interval,
		stop:     make(chan struct{}),
	}
}

func (p *usagePinger) run(ctx context.Context) {
	p.guardedTick(ctx)

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			p.guardedTick(ctx)
		case <-p.stop:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (p *usagePinger) guardedTick(ctx context.Context) {
	safe.RunMaintenance(ctx, p.logger, goroutineNameUsagePing, func() {
		p.tick(ctx)
	})
}

// tick sends the ping when this process wins the claim. Whatever happens, the
// schedule has already moved a day ahead: there is no retry.
func (p *usagePinger) tick(ctx context.Context) {
	claimed, err := p.store.ClaimUsagePing(ctx, usage.Interval)
	if err != nil {
		p.logger.DebugContext(ctx, "usage ping claim failed", slog.Any("error", err))

		return
	}

	if !claimed {
		return
	}

	report, err := usage.Build(ctx, p.store, p.cfg)
	if err == nil {
		err = usage.Send(ctx, p.client, p.cfg.Usage.URL, report)
	}

	status := usage.OutcomeStatus(err)
	if err != nil {
		p.logger.InfoContext(ctx, "Anonymous usage ping not delivered, next attempt in 24h", slog.String("status", status))
	} else {
		p.logger.DebugContext(ctx, "Anonymous usage ping delivered")
	}

	if err := p.store.RecordUsageOutcome(ctx, time.Now(), status); err != nil {
		p.logger.DebugContext(ctx, "failed to record the usage ping outcome", slog.Any("error", err))
	}
}

// Shutdown stops the loop. A ping in flight is bounded by its own timeout.
func (p *usagePinger) Shutdown(context.Context) error {
	if p == nil {
		return nil
	}

	p.stopOnce.Do(func() {
		close(p.stop)
	})

	return nil
}
