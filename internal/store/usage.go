package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// The usage ping's own parameter group. Everything the ping needs to persist —
// its identity and its schedule — lives here, so a fresh store gets a fresh
// identity and an upgrade keeps the existing one.
const (
	GroupUsage = "usage"

	// KeyUsageInstallUID is a random UUIDv4, generated once and kept forever.
	// Nothing on the host is derived from it, and nothing derives it.
	KeyUsageInstallUID = "install_uid"
	// KeyUsageEnrolledAt is when the identity was created.
	KeyUsageEnrolledAt = "enrolled_at"
	// KeyUsageFirstVersion is the version that created the identity, empty for
	// an install that predates the ping.
	KeyUsageFirstVersion = "first_version"
	// KeyUsageFirstInstalledAt is the install's best-known birth date.
	KeyUsageFirstInstalledAt = "first_installed_at"
	// KeyUsageNextPingAt is when the next ping is due. Claimed with a
	// conditional UPDATE, which is what keeps replicas from all sending.
	KeyUsageNextPingAt = "next_ping_at"
	// KeyUsageLastSentAt / KeyUsageLastStatus record the last attempt.
	KeyUsageLastSentAt = "last_sent_at"
	KeyUsageLastStatus = "last_status"
)

// ErrUsageIdentityMissing means the identity was absent right after it was
// written, which only a concurrent delete of the usage parameters explains.
var ErrUsageIdentityMissing = errors.New("usage identity missing right after it was written")

// usageTimeLayout is how the usage timestamps are stored: RFC 3339 in UTC, the
// same text PostgreSQL's to_char below produces, so both sides can write them.
const usageTimeLayout = time.RFC3339

// usageLegacyInstallAge is how old the first user must be for the install to
// count as one that predates the ping: older than that, its birth date is the
// first user's, and its first version is unknown.
const usageLegacyInstallAge = time.Hour

// UsageIdentity is the install's anonymous identity.
type UsageIdentity struct {
	InstallUID       string
	EnrolledAt       time.Time
	FirstVersion     string
	FirstInstalledAt time.Time
}

// UsageState is what an operator reads about the ping: its identity, if any,
// and its schedule.
type UsageState struct {
	Identity   *UsageIdentity
	NextPingAt *time.Time
	LastSentAt *time.Time
	LastStatus string
}

// insertParameterIfAbsent writes a parameter only when none exists. Several
// replicas booting together race here, and the unique index settles it.
func (s *Store) insertParameterIfAbsent(ctx context.Context, groupKey, key, value string) error {
	_, err := s.db.NewRaw(
		`INSERT INTO global_parameters (group_key, key, value, updated_at)
		VALUES (?, ?, ?, NOW())
		ON CONFLICT (group_key, key) WHERE deleted_at IS NULL DO NOTHING`,
		groupKey, key, value,
	).Exec(ctx)
	if err != nil {
		return fmt.Errorf("failed to insert parameter %s.%s: %w", groupKey, key, err)
	}

	return nil
}

// EnsureUsageIdentity creates the install's identity when it does not exist
// yet, then returns the stored one. Safe to call from every replica at every
// start: the first writer wins and the others read what it wrote.
//
// The first ping is scheduled firstDelay after enrolment, so an install that is
// tried and thrown away within the day never sends anything.
func (s *Store) EnsureUsageIdentity(ctx context.Context, currentVersion string, firstDelay time.Duration) (UsageIdentity, error) {
	now := time.Now().UTC()

	firstInstalledAt := now
	firstVersion := currentVersion

	// An install that predates the ping: its oldest user (the default admin
	// is created at first start) dates it, and its first version is unknown.
	var oldest *time.Time
	if err := s.db.NewRaw(`SELECT MIN(created_at) FROM users`).Scan(ctx, &oldest); err != nil {
		return UsageIdentity{}, fmt.Errorf("failed to read the oldest user: %w", err)
	}

	if oldest != nil && now.Sub(*oldest) > usageLegacyInstallAge {
		firstInstalledAt = oldest.UTC()
		firstVersion = ""
	}

	values := []struct{ key, value string }{
		{KeyUsageInstallUID, uuid.NewString()},
		{KeyUsageEnrolledAt, now.Format(usageTimeLayout)},
		{KeyUsageFirstVersion, firstVersion},
		{KeyUsageFirstInstalledAt, firstInstalledAt.Format(usageTimeLayout)},
		{KeyUsageNextPingAt, now.Add(firstDelay).Format(usageTimeLayout)},
	}

	for _, v := range values {
		if err := s.insertParameterIfAbsent(ctx, GroupUsage, v.key, v.value); err != nil {
			return UsageIdentity{}, err
		}
	}

	state, err := s.GetUsageState(ctx)
	if err != nil {
		return UsageIdentity{}, err
	}

	if state.Identity == nil {
		return UsageIdentity{}, ErrUsageIdentityMissing
	}

	return *state.Identity, nil
}

// GetUsageState reads the usage parameters. It never writes: an install whose
// ping is off has no identity, and reading its state must not create one.
func (s *Store) GetUsageState(ctx context.Context) (UsageState, error) {
	params, err := s.GetParameters(ctx, GroupUsage)
	if err != nil {
		return UsageState{}, err
	}

	values := make(map[string]string, len(params))
	for _, p := range params {
		values[p.Key] = p.Value
	}

	var state UsageState

	if uid := values[KeyUsageInstallUID]; uid != "" {
		state.Identity = &UsageIdentity{
			InstallUID:       uid,
			EnrolledAt:       parseUsageTime(values[KeyUsageEnrolledAt]),
			FirstVersion:     values[KeyUsageFirstVersion],
			FirstInstalledAt: parseUsageTime(values[KeyUsageFirstInstalledAt]),
		}
	}

	if t := parseUsageTime(values[KeyUsageNextPingAt]); !t.IsZero() {
		state.NextPingAt = &t
	}

	if t := parseUsageTime(values[KeyUsageLastSentAt]); !t.IsZero() {
		state.LastSentAt = &t
	}

	state.LastStatus = values[KeyUsageLastStatus]

	return state, nil
}

func parseUsageTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}

	t, err := time.Parse(usageTimeLayout, raw)
	if err != nil {
		return time.Time{}
	}

	return t.UTC()
}

// ClaimUsagePing reports whether this process should send the ping now. When
// the ping is due it moves next_ping_at interval ahead in the same statement,
// so of several replicas asking at once exactly one gets true. The clock is
// the database's, which all replicas share.
func (s *Store) ClaimUsagePing(ctx context.Context, interval time.Duration) (bool, error) {
	res, err := s.db.NewRaw(
		`UPDATE global_parameters
		SET value = to_char((NOW() + make_interval(secs => ?)) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
			updated_at = NOW()
		WHERE group_key = ? AND key = ? AND deleted_at IS NULL
			AND value::timestamptz <= NOW()`,
		interval.Seconds(), GroupUsage, KeyUsageNextPingAt,
	).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to claim the usage ping: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("failed to read the usage ping claim: %w", err)
	}

	return n == 1, nil
}

// RecordUsageOutcome stores when the last ping was attempted and how it went
// ("ok", or "error: <short class>", never a response body).
func (s *Store) RecordUsageOutcome(ctx context.Context, at time.Time, status string) error {
	if err := s.SetParameter(ctx, GroupUsage, KeyUsageLastSentAt, at.UTC().Format(usageTimeLayout)); err != nil {
		return err
	}

	return s.SetParameter(ctx, GroupUsage, KeyUsageLastStatus, status)
}

// UsageCounts is what the install uses, as counts. Every field is a count or a
// count per built-in kind: nothing an operator or a user typed is in here, no
// name, host, label or statement.
type UsageCounts struct {
	Users       int64
	UsersByRole map[string]int64

	// Servers are database targets; tunnels (ssh, kubernetes) are counted apart.
	Servers           int64
	ServersByProtocol map[string]int64
	ServersViaTunnel  int64
	Tunnels           int64
	TunnelsByType     map[string]int64

	UserGroups   int64
	ServerGroups int64

	GrantDefinitions                     int64
	GrantDefinitionsByControl            map[string]int64
	GrantDefinitionsAutoApprove          int64
	GrantDefinitionsWithQuota            int64
	GrantDefinitionsWithStatementTimeout int64
	ActiveGrants                         int64
	GrantRequests30d                     int64
	APIKeys                              int64
	IdentitiesByProvider                 map[string]int64
	Connections24h                       int64
	Connections24hByProtocol             map[string]int64
	Queries24h                           int64
	Instances                            int64
	StorageServerVersionNum              int64
}

// usageCountRow is one (kind, n) pair of a GROUP BY.
type usageCountRow struct {
	Kind string `bun:"kind"`
	N    int64  `bun:"n"`
}

// GetUsageCounts counts what the install uses. Soft-deleted users and servers,
// archived or disabled grant definitions, revoked or expired grants and keys are left out.
// The kind strings come straight from the database; the caller keeps only the
// built-in ones (see internal/usage), so a value nobody planned for is never
// reported under its own name.
func (s *Store) GetUsageCounts(ctx context.Context) (UsageCounts, error) {
	var c UsageCounts

	scalars := []struct {
		dst   *int64
		query string
	}{
		{&c.Users, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`},
		{&c.Servers, `SELECT COUNT(*) FROM servers WHERE deleted_at IS NULL AND protocol NOT IN ('ssh', 'kubernetes')`},
		{&c.ServersViaTunnel, `SELECT COUNT(*) FROM servers WHERE deleted_at IS NULL AND protocol NOT IN ('ssh', 'kubernetes') AND via_uid IS NOT NULL`},
		{&c.Tunnels, `SELECT COUNT(*) FROM servers WHERE deleted_at IS NULL AND protocol IN ('ssh', 'kubernetes')`},
		{&c.UserGroups, `SELECT COUNT(*) FROM user_groups`},
		{&c.ServerGroups, `SELECT COUNT(*) FROM server_groups`},
		{&c.GrantDefinitions, `SELECT COUNT(*) FROM grant_definitions WHERE archived_at IS NULL AND is_active`},
		{&c.GrantDefinitionsAutoApprove, `SELECT COUNT(*) FROM grant_definitions WHERE archived_at IS NULL AND is_active AND auto_approve`},
		{&c.GrantDefinitionsWithQuota, `SELECT COUNT(*) FROM grant_definitions WHERE archived_at IS NULL AND is_active AND (max_query_counts IS NOT NULL OR max_bytes_transferred IS NOT NULL)`},
		{&c.GrantDefinitionsWithStatementTimeout, `SELECT COUNT(*) FROM grant_definitions WHERE archived_at IS NULL AND is_active AND statement_timeout_seconds IS NOT NULL`},
		{&c.ActiveGrants, `SELECT COUNT(*) FROM access_grants WHERE revoked_at IS NULL AND starts_at <= NOW() AND expires_at > NOW()`},
		{&c.GrantRequests30d, `SELECT COUNT(*) FROM grant_requests WHERE requested_at > NOW() - INTERVAL '30 days'`},
		{&c.APIKeys, `SELECT COUNT(*) FROM api_keys WHERE key_type = 'api' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())`},
		{&c.Connections24h, `SELECT COUNT(*) FROM connections WHERE connected_at > NOW() - INTERVAL '24 hours'`},
		{&c.Queries24h, `SELECT COALESCE(SUM(queries), 0) FROM connections WHERE connected_at > NOW() - INTERVAL '24 hours'`},
		{&c.Instances, `SELECT COUNT(*) FROM instances WHERE last_seen_at > NOW() - INTERVAL '15 minutes'`},
		{&c.StorageServerVersionNum, `SELECT current_setting('server_version_num')::bigint`},
	}

	for _, sc := range scalars {
		if err := s.db.NewRaw(sc.query).Scan(ctx, sc.dst); err != nil {
			return UsageCounts{}, fmt.Errorf("failed to count usage (%s): %w", sc.query, err)
		}
	}

	groups := []struct {
		dst   *map[string]int64
		query string
	}{
		{&c.UsersByRole, `SELECT r::text AS kind, COUNT(*) AS n FROM users, unnest(roles) AS r WHERE deleted_at IS NULL GROUP BY r`},
		{&c.ServersByProtocol, `SELECT protocol AS kind, COUNT(*) AS n FROM servers WHERE deleted_at IS NULL AND protocol NOT IN ('ssh', 'kubernetes') GROUP BY protocol`},
		{&c.TunnelsByType, `SELECT protocol AS kind, COUNT(*) AS n FROM servers WHERE deleted_at IS NULL AND protocol IN ('ssh', 'kubernetes') GROUP BY protocol`},
		{&c.GrantDefinitionsByControl, `SELECT ctl AS kind, COUNT(*) AS n FROM grant_definitions, unnest(controls) AS ctl WHERE archived_at IS NULL AND is_active GROUP BY ctl`},
		{&c.IdentitiesByProvider, `SELECT provider AS kind, COUNT(*) AS n FROM user_identities WHERE deleted_at IS NULL GROUP BY provider`},
		{&c.Connections24hByProtocol, `SELECT s.protocol AS kind, COUNT(*) AS n FROM connections c JOIN servers s ON s.uid = c.database_id WHERE c.connected_at > NOW() - INTERVAL '24 hours' GROUP BY s.protocol`},
	}

	for _, g := range groups {
		var rows []usageCountRow
		if err := s.db.NewRaw(g.query).Scan(ctx, &rows); err != nil {
			return UsageCounts{}, fmt.Errorf("failed to count usage (%s): %w", g.query, err)
		}

		m := make(map[string]int64, len(rows))
		for _, r := range rows {
			m[r.Kind] += r.N
		}

		*g.dst = m
	}

	return c, nil
}
