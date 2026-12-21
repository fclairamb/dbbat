package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/uptrace/bun/migrate"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/migrations"
)

// Store provides access to the database
type Store struct {
	db          *bun.DB
	storageDSN  string                    // Parsed storage DSN for security validation
	authCache   *cache.AuthCache          // Optional auth cache for API key verification
	revocations *cache.RevocationRegistry // In-process fan-out of grant revocations to live proxy sessions
	sessions    *cache.SessionRegistry    // In-process fan-out of per-session terminations, keyed by connection uid
	usage       *cache.UsageRegistry      // In-process per-grant consumption shared by the live sessions of a grant
	instanceID  string                    // Identifies this process among the replicas sharing this store
	runID       string                    // Identifies this *run*: minted here, never configurable

	// terminationNotifier is fired, fire-and-forget, whenever dbbat ends a
	// session for a reason worth a human's attention. Optional, mirroring
	// shared.ApprovalEscalator: nil when Slack notifications are not
	// configured or the operator turned terminations off. See
	// termination_notify.go.
	terminationNotifier TerminationNotifier

	// grantBytes holds the byte soft limit's instance default and notifier.
	// Atomic because the heartbeat goroutine that sweeps it starts before the
	// API server that owns the Slack client. See grant_bytes_notify.go.
	grantBytes atomic.Pointer[grantBytesSettings]

	// chainKey is the HMAC key sealing the audit and query chains — an HKDF
	// subkey of the master encryption key, never the master key itself and
	// never written anywhere. Empty disables chaining. See chain.go.
	chainKey []byte

	// codeKey is the HMAC key under which device codes and login exchange
	// codes are hashed before they land in oauth_states — another HKDF subkey
	// of the master key. See capability_code.go.
	codeKey []byte

	// queryRetention is the configured DBB_RETENTION_QUERIES_DELETE_AFTER — the
	// *statement* window, never the ledger window DBB_RETENTION_CONNECTIONS_DELETE_AFTER
	// governs. The sweep itself takes both windows as arguments
	// (CleanupOldQueryRows), so this is not what drives deletion; it is what
	// lets a reader tell a session retention emptied from one somebody emptied.
	// See StatementsPastRetention.
	queryRetention time.Duration

	// archiveRetention is the configured DBB_RETENTION_QUERIES_ARCHIVE_AFTER,
	// the instance-level archive window before the parameter overrides it.
	archiveRetention time.Duration

	// connectionClosed is called with the server of every connection this
	// process closes (see SetConnectionClosedHook): it wakes the retention
	// sweeper. Atomic: set after the store is shared.
	connectionClosed atomic.Pointer[func(serverUID uuid.UUID, closedAt time.Time)]

	// auditChain caches the head of the store-wide audit chain; queryChains
	// caches one head per live connection; rowChains caches one head per query
	// whose result rows are being captured.
	auditChain  chainState
	queryChains *queryChains
	rowChains   *queryChains

	// rowSeals batches the sealed copies of finished captures' row stamps
	// into query.rows_sealed audit entries. See chain_sealed.go.
	rowSeals rowSealBatcher

	// limitsCache memoizes the limits.* and tagging.* parameter groups for a
	// few seconds. The per-statement timeout and the tagging decision are
	// each read once per *connection* on five protocols; without this every
	// login would be an extra round trip for values operators change a
	// handful of times a year. See ResolveStatementTimeoutCached and
	// ResolveTaggingCached.
	limitsCache limitsCache
}

// limitsCache is the process-wide memo behind ResolveStatementTimeoutCached
// and ResolveTaggingCached. Process-wide rather than per-proxy so that an
// operator writing either parameter group through the API can drop *every*
// reader's copy at once (InvalidateLimits).
type limitsCache struct {
	mu      sync.Mutex
	value   Limits
	tagging Tagging
	readAt  time.Time
}

// Options configures Store creation.
type Options struct {
	// DropTablesFirst drops all tables before running migrations (for test mode)
	DropTablesFirst bool

	// InstanceID identifies this dbbat process among the replicas sharing the
	// store. It is stamped on every connection row this process opens, which is
	// what lets CloseOrphanedConnections reconcile *its own* leftovers without
	// touching another replica's live sessions. Empty disables that reconcile
	// rather than widening it.
	InstanceID string

	// EncryptionKey is the master AES-256 key (DBB_KEY / DBB_KEYFILE). The
	// store keeps only an HKDF subkey of it, used to seal the tamper-evident
	// audit and query chains. Empty leaves those rows unchained — which is
	// what every test store that does not care about the chain gets, and what
	// a serving process never gets, because config always resolves a key.
	EncryptionKey []byte

	// QueryRetention is the configured query-history retention window
	// (DBB_RETENTION_QUERIES_DELETE_AFTER), zero when retention is disabled — the
	// default. Chain verification needs it to judge a session whose statements
	// are *all* gone: retention can only account for that when the session ran
	// entirely before the retention cutoff. Zero therefore means "nothing
	// legitimately deletes statements here", which is the strictest reading.
	//
	// It is emphatically the **query** window, not the connection one: the
	// ledger window (DBB_RETENTION_CONNECTIONS_DELETE_AFTER) decides whether the session row
	// still exists, never how many of its statements survive. Feeding it the
	// longer of the two would excuse sessions nothing legitimately emptied.
	QueryRetention time.Duration

	// ArchiveRetention is DBB_RETENTION_QUERIES_ARCHIVE_AFTER, the instance
	// archive window the retention.queries.archive_after parameter overrides.
	ArchiveRetention time.Duration
}

// New creates a new Store instance and runs migrations
func New(ctx context.Context, dsn string, opts ...Options) (*Store, error) {
	var options Options
	if len(opts) > 0 {
		options = opts[0]
	}

	routePgdriverLogsToSlog()

	// Create connection using pgdriver
	sqldb := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))

	// Configure connection pool
	sqldb.SetMaxOpenConns(25)
	sqldb.SetMaxIdleConns(25)
	sqldb.SetConnMaxLifetime(5 * time.Minute)

	// Create bun.DB
	db := bun.NewDB(sqldb, pgdialect.New())

	// Test connection
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	s := &Store{
		db:          db,
		storageDSN:  dsn,
		revocations: cache.NewRevocationRegistry(),
		sessions:    cache.NewSessionRegistry(),
		usage:       cache.NewUsageRegistry(),
		instanceID:  options.InstanceID,
		// Minted here rather than taken from Options: the run id must identify
		// one live process, and anything an operator can set — including
		// DBB_INSTANCE_ID — can end up shared by several replicas. UUIDv7 so
		// it also sorts by start time, which makes a registry dump readable.
		runID:            newUIDv7().String(),
		queryChains:      newQueryChains(),
		rowChains:        newQueryChains(),
		queryRetention:   options.QueryRetention,
		archiveRetention: options.ArchiveRetention,
	}

	if len(options.EncryptionKey) > 0 {
		// Each purpose gets its own HKDF subkey of the master key: the
		// audit/query chain MAC key and the capability-code hashing key.
		subkeys := []struct {
			dst  *[]byte
			info string
		}{
			{&s.chainKey, crypto.AuditChainInfo},
			{&s.codeKey, crypto.CapabilityCodeInfo},
		}

		for _, sk := range subkeys {
			key, err := crypto.DeriveSubkey(options.EncryptionKey, sk.info)
			if err != nil {
				_ = db.Close()

				return nil, fmt.Errorf("failed to derive the %s key: %w", sk.info, err)
			}

			*sk.dst = key
		}
	}

	// Drop-then-migrate is one schema change, so it happens under a single hold
	// of the migration lock: a replica starting next waits for the finished
	// schema rather than observing the half-dropped one.
	err := s.withMigrationLock(ctx, func(ctx context.Context) error {
		// Drop all tables first if requested (for test mode)
		if options.DropTablesFirst {
			if err := s.DropAllTables(ctx); err != nil {
				return fmt.Errorf("failed to drop tables: %w", err)
			}
		}

		// Run migrations
		if err := s.runMigrations(ctx); err != nil {
			return fmt.Errorf("failed to run migrations: %w", err)
		}

		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return s, nil
}

// Close closes the database connection pool
func (s *Store) Close() {
	s.closeRowSeals()

	if err := s.db.Close(); err != nil {
		slog.ErrorContext(context.Background(), "failed to close database", slog.Any("error", err))
	}
}

// Health checks if the database is healthy
func (s *Store) Health(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// DB returns the underlying bun.DB for advanced operations
func (s *Store) DB() *bun.DB {
	return s.db
}

// Now returns the *database server's* clock.
//
// Anything whose window is later evaluated in SQL against NOW() has to be
// stamped from here rather than from time.Now(): dbbat and its store are two
// machines, their clocks are only ever approximately equal, and a grant
// stamped a few milliseconds in the store's future is refused by the auth path
// (`starts_at <= NOW()` in GetActiveGrant) for exactly as long as the skew
// lasts. See dbNow.
//
// Which writers must use it, decided site by site when the short TTLs were
// moved over:
//
//   - Production code writing a bound that SQL later judges — grant windows
//     (IssueGrant, ApproveGrantRequest) and the oauth_states TTLs (device
//     authorizations, login exchanges, OAuth CSRF states) — must. The last
//     three do it SQL-side, inside the insert, so there is no extra round
//     trip: see CreateOAuthState.
//   - Integration fixtures that insert a window into a real store and then
//     drive the auth path over it must too, because the container's clock is
//     nobody's guarantee — internal/proxy/testsupport does.
//   - Unit tests holding a store.Grant in memory (internal/mcp,
//     internal/proxy/*) need not: no database ever judges those bounds, so
//     there is only one clock. Same for a Go value compared against
//     time.Now() on both sides, like an APIKey's expiry.
//   - This package's own tests keep time.Now() for the same reason, margins
//     notwithstanding: several of them stamp `starts_at: now` with no margin
//     at all, and it is harmless because nothing filters those rows on it.
//     They assert on the value CreateGrant returns, or fetch it back with
//     GetGrantByUID — a primary-key lookup with no window predicate. The
//     moment a test reads a row through GetActiveGrant instead, the SQL
//     window filter is in play and it has to stamp from here, whatever the
//     margin: a zero-margin window issued and immediately read back through
//     that filter is precisely the parent flake.
//
// So the criterion is "is this window ever judged by SQL?", not "is the
// margin wide enough". Margin width only buys comfort where the answer is
// already yes.
func (s *Store) Now(ctx context.Context) (time.Time, error) {
	return dbNow(ctx, s.db)
}

// dbNow reads the database clock through the given handle — a *bun.DB or an
// open transaction. Inside a transaction NOW() is the transaction's start
// timestamp, which is what callers issuing a row in that transaction want: it
// is at or before every subsequent statement's NOW(), so a window opened at
// that instant is already open by the time anyone can read the row.
func dbNow(ctx context.Context, db bun.IDB) (time.Time, error) {
	var now time.Time
	if err := db.NewSelect().ColumnExpr("NOW()").Scan(ctx, &now); err != nil {
		return time.Time{}, fmt.Errorf("failed to read the database clock: %w", err)
	}

	return now, nil
}

// SetAuthCache sets the authentication cache for API key verification.
func (s *Store) SetAuthCache(authCache *cache.AuthCache) {
	s.authCache = authCache
}

// SetInstanceID sets the identifier stamped on the connection rows this process
// opens. See Options.InstanceID.
func (s *Store) SetInstanceID(instanceID string) {
	s.instanceID = instanceID
}

// SetTerminationNotifier installs the optional collaborator fired after dbbat
// ends a session on its own. Nil (the zero value, never explicitly set) is a
// silent no-op — see TerminationNotifier.
func (s *Store) SetTerminationNotifier(notifier TerminationNotifier) {
	s.terminationNotifier = notifier
}

// InstanceID returns the identifier this process stamps on connection rows.
func (s *Store) InstanceID() string {
	return s.instanceID
}

// SetRunID overrides the run id minted by New. Tests use it to impersonate
// another run — a previous one of this instance id, or a live peer sharing the
// id; a serving process never calls it, because a run id that is not unique to
// one live process defeats the whole point of having one.
func (s *Store) SetRunID(runID string) {
	s.runID = runID
}

// RunID returns the identifier of this run: unique per live process, unlike the
// instance id, which an operator can pin to the same value on every replica.
func (s *Store) RunID() string {
	return s.runID
}

// currentRunID is the run id to stamp on the rows this process writes, or nil
// when it has none — a zero-value Store, which only tests build. NULL then
// carries the same meaning as it does on a row written before run tracking
// existed: no run vouches for it, so it is judged by its instance id alone.
func (s *Store) currentRunID() *string {
	if s.runID == "" {
		return nil
	}

	runID := s.runID

	return &runID
}

// Revocations returns the process-wide grant-revocation registry that live
// proxy sessions register with and the API's revoke handler signals. Always
// non-nil for a store built via New. Nil-safe on both a nil *Store receiver and
// a zero-value store (some tests build sessions without a real store); the
// returned registry's own methods are also nil-safe, so callers never have to
// nil-check.
func (s *Store) Revocations() *cache.RevocationRegistry {
	if s == nil {
		return nil
	}

	return s.revocations
}

// Sessions returns the process-wide live-session registry, keyed by connection
// uid: live proxy sessions register with it, and both the terminate endpoint
// (for a session this replica happens to own) and the cross-instance poller
// signal it.
//
// Same nil-safety contract as Revocations: nil on a nil or zero-value store,
// and the registry's own methods are nil-safe, so callers never nil-check.
func (s *Store) Sessions() *cache.SessionRegistry {
	if s == nil {
		return nil
	}

	return s.sessions
}

// Usage returns the process-wide per-grant consumption registry the quota
// checks of live sessions read. Nil-safe like Revocations.
func (s *Store) Usage() *cache.UsageRegistry {
	if s == nil {
		return nil
	}

	return s.usage
}

// migrationAdvisoryLockKey is the PostgreSQL advisory-lock key that serializes
// the schema step across every process sharing this storage database. The value
// is the ASCII bytes of "DBBAT": arbitrary, but stable across dbbat versions
// (changing it would let an old and a new replica migrate concurrently) and
// unlikely to collide with another application's advisory locks.
const migrationAdvisoryLockKey int64 = 0x4442424154

const (
	// migrationLockWait bounds how long we wait for a peer replica to finish its
	// own migrations before giving up on the lock. Generous: a cold database
	// applying every migration from scratch is the slow case we must not cut off.
	migrationLockWait = 5 * time.Minute

	// migrationLockPoll is how often we retry pg_try_advisory_lock while waiting.
	migrationLockPoll = 100 * time.Millisecond
)

// withMigrationLock runs fn while holding the advisory lock that serializes
// schema changes across the replicas sharing this database.
//
// It exists because bun's migrator is not concurrency-safe on a *fresh*
// database: Init issues CREATE TABLE IF NOT EXISTS for bun_migrations and
// bun_migration_locks, and two of those racing inside PostgreSQL fail with
// `duplicate key value violates unique constraint "pg_class_relname_nsp_index"`
// rather than politely no-opping. Migrate is no safer — nothing stops two
// replicas from applying the same pending migration at once.
//
// The lock is taken on a connection pinned out of the pool, because a
// session-level advisory lock belongs to the session that took it: taking it on
// one pooled connection and releasing it on another would leak it for the
// lifetime of the process. fn runs on the regular pool, so it cannot deadlock
// against the pinned session — and PostgreSQL advisory locks are re-entrant
// within a session anyway, so even a nested acquisition would just stack.
//
// Not being able to lock is never fatal. A role without rights to the advisory
// lock functions, a database that does not implement them, or a peer holding
// the lock for longer than migrationLockWait all fall through to running the
// migrations unserialized — exactly the behavior that predates this lock.
func (s *Store) withMigrationLock(ctx context.Context, fn func(context.Context) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		slog.WarnContext(ctx, "could not pin a connection for the migration lock, migrating unserialized",
			slog.Any("error", err))

		return fn(ctx)
	}

	locked := s.acquireMigrationLock(ctx, conn)

	defer func() {
		if locked {
			// Released on a context detached from ctx: a caller canceling mid-migration
			// must still give the lock back, or the next replica waits out the full
			// migrationLockWait for nothing.
			if _, err := conn.ExecContext(context.WithoutCancel(ctx),
				"SELECT pg_advisory_unlock(?)", migrationAdvisoryLockKey); err != nil {
				slog.WarnContext(ctx, "failed to release the migration advisory lock",
					slog.Any("error", err))
			}
		}

		if err := conn.Close(); err != nil {
			slog.WarnContext(ctx, "failed to return the migration lock connection to the pool",
				slog.Any("error", err))
		}
	}()

	return fn(ctx)
}

// acquireMigrationLock polls pg_try_advisory_lock on the pinned connection until
// it wins, the wait budget runs out, or the context ends. It reports whether the
// lock is actually held — the caller unlocks only then, so a failed acquisition
// can never unlock a peer's hold. Polling rather than blocking in
// pg_advisory_lock keeps a stuck peer from hanging startup forever.
func (s *Store) acquireMigrationLock(ctx context.Context, conn bun.Conn) bool {
	deadline := time.Now().Add(migrationLockWait)
	waited := false

	for {
		var acquired bool

		err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(?)", migrationAdvisoryLockKey).Scan(&acquired)
		if err != nil {
			// The functions are missing, or the role may not call them: nothing to
			// retry, so stop asking and let the migrations run unserialized.
			slog.WarnContext(ctx, "could not take the migration advisory lock, migrating unserialized",
				slog.Any("error", err))

			return false
		}

		if acquired {
			if waited {
				slog.InfoContext(ctx, "migration advisory lock acquired after waiting for another replica")
			}

			return true
		}

		if time.Now().After(deadline) {
			slog.WarnContext(ctx, "gave up waiting for the migration advisory lock, migrating unserialized",
				slog.Duration("waited", migrationLockWait))

			return false
		}

		if !waited {
			slog.InfoContext(ctx, "another replica is migrating, waiting for the migration advisory lock")

			waited = true
		}

		select {
		case <-ctx.Done():
			slog.WarnContext(ctx, "context ended while waiting for the migration advisory lock, migrating unserialized",
				slog.Any("error", ctx.Err()))

			return false
		case <-time.After(migrationLockPoll):
		}
	}
}

// runMigrations runs the database schema migrations
func (s *Store) runMigrations(ctx context.Context) error {
	migrator := migrate.NewMigrator(s.db, migrations.Migrations)

	// Initialize bun_migrations table
	if err := migrator.Init(ctx); err != nil {
		return fmt.Errorf("failed to init migrator: %w", err)
	}

	// Run pending migrations
	group, err := migrator.Migrate(ctx)
	if err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	if group.IsZero() {
		slog.DebugContext(ctx, "No new migrations to run")
	} else {
		slog.InfoContext(ctx, "Migrations applied", slog.Int64("group", group.ID), slog.Int("migrations", len(group.Migrations)))
	}

	return nil
}

// Migrate runs all pending migrations (for CLI command)
func (s *Store) Migrate(ctx context.Context) error {
	return s.withMigrationLock(ctx, s.runMigrations)
}

// Rollback rolls back the last migration group
func (s *Store) Rollback(ctx context.Context) error {
	return s.withMigrationLock(ctx, s.rollback)
}

func (s *Store) rollback(ctx context.Context) error {
	migrator := migrate.NewMigrator(s.db, migrations.Migrations)

	if err := migrator.Init(ctx); err != nil {
		return fmt.Errorf("failed to init migrator: %w", err)
	}

	group, err := migrator.Rollback(ctx)
	if err != nil {
		return fmt.Errorf("failed to rollback migrations: %w", err)
	}

	if group.IsZero() {
		slog.InfoContext(ctx, "No migrations to rollback")
	} else {
		slog.InfoContext(ctx, "Migrations rolled back", slog.Int64("group", group.ID), slog.Int("migrations", len(group.Migrations)))
	}

	return nil
}

// MigrationInfo contains information about a migration
type MigrationInfo struct {
	Name       string
	MigratedAt time.Time
}

// DropAllTables drops all application tables and types (for test mode)
// This should be called BEFORE migrations to ensure a fresh start
func (s *Store) DropAllTables(ctx context.Context) error {
	// Tables to drop in order (respecting foreign key constraints)
	// Must be in reverse dependency order
	tables := []string{
		"query_rows",
		"queries",
		"connections",
		"instances",
		"grant_request_approvals",
		"grant_requests",
		"grant_definitions",
		"access_grants",
		"api_keys",
		"audit_log",
		"oauth_states",
		"user_identities",
		"user_group_members",
		"user_groups",
		"server_group_members",
		"server_groups",
		"global_parameters",
		"servers",
		"databases", // pre-20260716120000 table name; drop in case of a stale dev DB
		"users",
		"bun_migrations",
		"bun_migration_locks",
	}

	for _, table := range tables {
		_, err := s.db.NewDropTable().
			Table(table).
			IfExists().
			Cascade().
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("failed to drop table %s: %w", table, err)
		}
	}

	// Drop custom types
	types := []string{
		"user_role",
	}

	for _, typeName := range types {
		_, err := s.db.ExecContext(ctx, "DROP TYPE IF EXISTS "+typeName+" CASCADE")
		if err != nil {
			return fmt.Errorf("failed to drop type %s: %w", typeName, err)
		}
	}

	slog.InfoContext(ctx, "All tables and types dropped for test mode")
	return nil
}

// MigrationStatus returns the status of all migrations
func (s *Store) MigrationStatus(ctx context.Context) ([]MigrationInfo, error) {
	var result []MigrationInfo

	// Reads the migration state, but Init still creates the bookkeeping tables on
	// a fresh database, so it races a starting replica exactly like Migrate does.
	err := s.withMigrationLock(ctx, func(ctx context.Context) error {
		migrator := migrate.NewMigrator(s.db, migrations.Migrations)

		if err := migrator.Init(ctx); err != nil {
			return fmt.Errorf("failed to init migrator: %w", err)
		}

		ms, err := migrator.MigrationsWithStatus(ctx)
		if err != nil {
			return fmt.Errorf("failed to get migration status: %w", err)
		}

		result = make([]MigrationInfo, len(ms))
		for i, m := range ms {
			result[i] = MigrationInfo{
				Name:       m.Name,
				MigratedAt: m.MigratedAt,
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// DSNComponents holds parsed PostgreSQL DSN components for comparison
type DSNComponents struct {
	Host   string
	Port   string
	Server string
}

// parsePostgresDSN parses a PostgreSQL DSN and extracts host, port, and database.
// Supports both URL format (postgres://...) and key-value format (host=... port=...).
func parsePostgresDSN(dsn string) (*DSNComponents, error) {
	// Try URL format first
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, fmt.Errorf("failed to parse DSN URL: %w", err)
		}

		host := u.Hostname()
		port := u.Port()
		if port == "" {
			port = "5432"
		}

		database := strings.TrimPrefix(u.Path, "/")

		return &DSNComponents{
			Host:   normalizeHost(host),
			Port:   port,
			Server: database,
		}, nil
	}

	// Parse key-value format
	components := &DSNComponents{
		Port: "5432", // default
	}

	// Split on spaces, handling potential quoted values
	parts := strings.Fields(dsn)
	for _, part := range parts {
		idx := strings.Index(part, "=")
		if idx == -1 {
			continue
		}
		key := strings.ToLower(part[:idx])
		value := part[idx+1:]
		// Remove quotes if present
		value = strings.Trim(value, "'\"")

		switch key {
		case "host":
			components.Host = normalizeHost(value)
		case "port":
			components.Port = value
		case "dbname", "database":
			components.Server = value
		}
	}

	return components, nil
}

// normalizeHost normalizes host names to allow comparison.
// Treats localhost, 127.0.0.1, and ::1 as equivalent.
func normalizeHost(host string) string {
	host = strings.ToLower(host)
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return "localhost"
	default:
		return host
	}
}

// MatchesStorageDSN checks if a target database configuration matches the storage DSN.
// Returns true if the target appears to be the same database as DBBat storage.
func (s *Store) MatchesStorageDSN(host string, port int, databaseName string) bool {
	storage, err := parsePostgresDSN(s.storageDSN)
	if err != nil {
		// If we can't parse the storage DSN, err on the side of caution
		slog.WarnContext(context.Background(), "failed to parse storage DSN for comparison", slog.Any("error", err))
		return false
	}

	targetPort := fmt.Sprintf("%d", port)
	targetHost := normalizeHost(host)

	return storage.Host == targetHost &&
		storage.Port == targetPort &&
		storage.Server == databaseName
}
