package cache

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/fclairamb/dbbat/internal/safe"
)

// AuthFailureTracker throttles password guessing on the credential-checking
// endpoints. It keeps two counters:
//
//   - a backoff per (username, client IP): the escalating delays of
//     authBackoffDelays. Keying on the source as well as the account is what
//     stops a stranger who knows a username (admin always exists) from keeping
//     that account locked out with one wrong password every five minutes: their
//     failures lock out their own address, not the account.
//   - a coarse ceiling per username alone (AuthUsernameCeiling failures per
//     AuthUsernameCeilingWindow), the backstop against guessing spread across
//     many addresses. Crossing it blocks the username from every source until
//     the window ends, and is logged and audited by the caller (RecordFailure
//     reports the crossing) rather than happening silently.
//   - a failure budget per client IP alone (AuthSourceFailureBudget failures
//     per sliding AuthSourceFailureWindow, summed over every username), the
//     limit on password spraying: one source trying one or two passwords
//     against every account never trips the two counters above, which both
//     start afresh for each username. Once a source is over its budget,
//     CheckRateLimit refuses it for every username, before any hash is
//     checked. Only failures count, so a client authenticating correctly on
//     every request (HTTP Basic Auth) is never slowed down, and a success
//     does not clear the budget, so one known password cannot launder the
//     guesses made against other accounts.
type AuthFailureTracker struct {
	mu       sync.RWMutex
	failures map[authFailureKey]*failureRecord
	ceilings map[string]*ceilingRecord
	sources  map[string]*sourceRecord
}

// authFailureKey is the backoff key: one account as seen from one address.
type authFailureKey struct {
	username string
	ip       string
}

type failureRecord struct {
	count       int
	lastFailure time.Time
}

// ceilingRecord counts a username's failures, from any source, in a fixed
// window starting at its first failure.
type ceilingRecord struct {
	count       int
	windowStart time.Time
}

// sourceRecord holds the times of a client IP's most recent failures, any
// username, oldest first, at most AuthSourceFailureBudget of them: the
// budget is spent when that many fall inside the sliding window.
type sourceRecord struct {
	failures []time.Time
}

// Auth failure rate limiting constants
const (
	AuthFailureResetDuration   = 15 * time.Minute
	authFailureCleanupInterval = 5 * time.Minute

	// AuthUsernameCeiling failures against one username within
	// AuthUsernameCeilingWindow, summed over every source address, put that
	// username under a guessing burst until the window ends: every wrong
	// password, from any source, is answered 429 rather than 401, so the
	// failure feedback stops being useful at scale. The password is still
	// checked, and a correct one is let through and lifts the ceiling, so the
	// burst is a backstop against distributed guessing and not a lockout
	// lever.
	AuthUsernameCeiling       = 100
	AuthUsernameCeilingWindow = time.Hour

	// AuthSourceFailureBudget failed password checks from one client IP
	// within the sliding AuthSourceFailureWindow, whatever the usernames,
	// put that source in backoff for every username until the oldest of
	// them leaves the window. The rate (10 per minute) matches the
	// anonymous per-IP request limit PreAuthMiddleware puts on
	// POST /auth/login, but it covers every door that checks a dbbat
	// password: the API's Basic Auth and password-change routes and the
	// database proxy listeners.
	AuthSourceFailureBudget = 20
	AuthSourceFailureWindow = 2 * time.Minute
)

// goroutineNameAuthFailureSweep is what a panic in the stale-entry sweep is
// logged under. The tracker predates the server's logger and has no access to
// it, so the sweep reports through slog.Default().
const goroutineNameAuthFailureSweep = "auth failure tracker sweep"

// Backoff delays based on failure count
var authBackoffDelays = []struct {
	minFailures int
	delay       time.Duration
}{
	{10, 5 * time.Minute},
	{7, 2 * time.Minute},
	{5, 30 * time.Second},
	{3, 5 * time.Second},
}

// NewAuthFailureTracker creates a new auth failure tracker
func NewAuthFailureTracker() *AuthFailureTracker {
	tracker := &AuthFailureTracker{
		failures: make(map[authFailureKey]*failureRecord),
		ceilings: make(map[string]*ceilingRecord),
		sources:  make(map[string]*sourceRecord),
	}
	go tracker.cleanup()
	return tracker
}

// cleanup periodically removes stale entries
func (t *AuthFailureTracker) cleanup() {
	ticker := time.NewTicker(authFailureCleanupInterval)
	defer ticker.Stop()

	for range ticker.C {
		// Per turn, so a panic neither ends the process nor retires the sweep:
		// a tracker that stopped expiring entries would lock users out on stale
		// failure counts. See safe.RunMaintenance.
		safe.RunMaintenance(context.Background(), slog.Default(), goroutineNameAuthFailureSweep, func() {
			t.sweep(time.Now())
		})
	}
}

// sweep drops the entries that no longer throttle anything at now.
func (t *AuthFailureTracker) sweep(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for key, record := range t.failures {
		if now.Sub(record.lastFailure) > AuthFailureResetDuration {
			delete(t.failures, key)
		}
	}

	for username, record := range t.ceilings {
		if now.Sub(record.windowStart) > AuthUsernameCeilingWindow {
			delete(t.ceilings, username)
		}
	}

	for ip, record := range t.sources {
		if now.Sub(record.failures[len(record.failures)-1]) > AuthSourceFailureWindow {
			delete(t.sources, ip)
		}
	}
}

// CheckRateLimit reports whether username may attempt a password check from
// ip, under the per-(username, source) backoff and the source's failure
// budget. Returns (allowed, retryAfter in seconds). The username-wide
// ceiling is not consulted here: it never stops the password from being
// checked (see CeilingRetryAfter).
func (t *AuthFailureTracker) CheckRateLimit(username, ip string) (bool, int) {
	now := time.Now()

	t.mu.RLock()
	record, exists := t.failures[authFailureKey{username: username, ip: ip}]
	var recordCopy failureRecord
	if exists {
		recordCopy = *record
	}
	sourceRetryAfter := t.sourceRetryAfterLocked(ip, now)
	t.mu.RUnlock()

	if sourceRetryAfter > 0 {
		return false, sourceRetryAfter
	}

	if !exists {
		return true, 0
	}

	// Auto-reset after reset duration
	if now.Sub(recordCopy.lastFailure) > AuthFailureResetDuration {
		return true, 0
	}

	// Find applicable backoff delay
	for _, backoff := range authBackoffDelays {
		if recordCopy.count >= backoff.minFailures {
			blockedUntil := recordCopy.lastFailure.Add(backoff.delay)
			if now.Before(blockedUntil) {
				return false, retryAfterSeconds(blockedUntil.Sub(now))
			}
			break
		}
	}

	return true, 0
}

// sourceRetryAfterLocked returns the seconds until ip is back under its
// failure budget, or 0 when it is under it. The caller holds t.mu.
func (t *AuthFailureTracker) sourceRetryAfterLocked(ip string, now time.Time) int {
	source, exists := t.sources[ip]
	if !exists || len(source.failures) < AuthSourceFailureBudget {
		return 0
	}

	blockedUntil := source.failures[0].Add(AuthSourceFailureWindow)
	if !now.Before(blockedUntil) {
		return 0
	}

	return retryAfterSeconds(blockedUntil.Sub(now))
}

// CeilingRetryAfter returns the seconds left in username's guessing burst, or
// 0 when the username is under its ceiling. During a burst a wrong password
// is answered 429 with this Retry-After, from every source.
func (t *AuthFailureTracker) CeilingRetryAfter(username string) int {
	now := time.Now()

	t.mu.RLock()
	ceiling, exists := t.ceilings[username]
	var ceilingCopy ceilingRecord
	if exists {
		ceilingCopy = *ceiling
	}
	t.mu.RUnlock()

	if !exists || ceilingCopy.count < AuthUsernameCeiling {
		return 0
	}

	blockedUntil := ceilingCopy.windowStart.Add(AuthUsernameCeilingWindow)
	if !now.Before(blockedUntil) {
		return 0
	}

	return retryAfterSeconds(blockedUntil.Sub(now))
}

// retryAfterSeconds rounds a remaining block to whole seconds, at least one.
func retryAfterSeconds(d time.Duration) int {
	retryAfter := int(d.Seconds())
	if retryAfter < 1 {
		retryAfter = 1
	}

	return retryAfter
}

// RecordFailure records a failed authentication attempt for username from ip.
// It returns true exactly once per window: on the failure that brings the
// username to AuthUsernameCeiling, so the caller can log and audit it.
func (t *AuthFailureTracker) RecordFailure(username, ip string) bool {
	now := time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()

	key := authFailureKey{username: username, ip: ip}
	record, exists := t.failures[key]
	switch {
	case !exists:
		t.failures[key] = &failureRecord{count: 1, lastFailure: now}
	case now.Sub(record.lastFailure) > AuthFailureResetDuration:
		record.count = 1
		record.lastFailure = now
	default:
		record.count++
		record.lastFailure = now
	}

	t.recordSourceFailureLocked(ip, now)

	ceiling, exists := t.ceilings[username]
	if !exists || now.Sub(ceiling.windowStart) > AuthUsernameCeilingWindow {
		ceiling = &ceilingRecord{windowStart: now}
		t.ceilings[username] = ceiling
	}
	ceiling.count++

	return ceiling.count == AuthUsernameCeiling
}

// recordSourceFailureLocked adds a failure at now to ip's budget, keeping
// only the AuthSourceFailureBudget most recent ones. The caller holds t.mu
// for writing.
func (t *AuthFailureTracker) recordSourceFailureLocked(ip string, now time.Time) {
	source, exists := t.sources[ip]
	if !exists {
		source = &sourceRecord{failures: make([]time.Time, 0, AuthSourceFailureBudget)}
		t.sources[ip] = source
	}

	if len(source.failures) == AuthSourceFailureBudget {
		copy(source.failures, source.failures[1:])
		source.failures = source.failures[:AuthSourceFailureBudget-1]
	}
	source.failures = append(source.failures, now)
}

// ResetFailures clears, on a successful login, the backoff of username from
// ip and the username-wide ceiling: whoever holds the password has nothing
// left to guess, so a burst against the account ends with its owner's next
// correct login. The backoff of the other sources is left alone, and so is
// ip's failure budget: a password known for one account says nothing about
// the guesses made against the others. It returns
// the number of failures the ceiling had counted when it was reached, or 0
// when no guessing burst was active, so the caller can audit the success.
func (t *AuthFailureTracker) ResetFailures(username, ip string) int {
	now := time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, authFailureKey{username: username, ip: ip})

	ceiling, exists := t.ceilings[username]
	if !exists {
		return 0
	}
	delete(t.ceilings, username)

	if ceiling.count >= AuthUsernameCeiling && now.Before(ceiling.windowStart.Add(AuthUsernameCeilingWindow)) {
		return ceiling.count
	}

	return 0
}
