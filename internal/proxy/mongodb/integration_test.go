//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/mcp"
	"github.com/fclairamb/dbbat/internal/proxy/testsupport"
	"github.com/fclairamb/dbbat/internal/store"
)

// defaultMongoImage is the upstream image the integration suite runs against.
// Set MONGO_TEST_IMAGE=mongo:8 (or mongo:6) to run the same matrix on another
// server version — the proxy supports 6.0 / 7.0 / 8.0.
const defaultMongoImage = "mongo:7"

func mongoImage() string {
	if img := os.Getenv("MONGO_TEST_IMAGE"); img != "" {
		return img
	}

	return defaultMongoImage
}

const (
	fixtureUser = "dbbattest"
	fixturePass = "dbbattest"
	rootUser    = "root"
	rootPass    = "rootpw"
	testDBName  = "testdb"
)

// mongoWaitStrategy decides a mongo container is usable only once an
// *authenticated* round trip succeeds.
//
// "Port is listening" and "Waiting for connections" are both emitted before
// docker-entrypoint.sh has created the MONGO_INITDB_ROOT_USERNAME user: mongod
// accepts connections during initdb and only then gets its root user. Under
// Docker contention that window widens enough for the first proxied dial to
// land inside it, which surfaces as a misleading
// `(AuthenticationFailed) dbbat: upstream MongoDB connection failed` rather
// than as a readiness timeout. The mongosh exec is the only signal that means
// "the initdb root user exists" — if it authenticates, so can the proxy.
//
// mongosh ships in mongo:6 and later, which covers the whole matrix the proxy
// supports (6.0 / 7.0 / 8.0) and therefore every image MONGO_TEST_IMAGE is
// expected to hold. On a preferTLS container the exec still connects in
// plaintext over the loopback, so one strategy covers both fixtures.
func mongoWaitStrategy() wait.Strategy {
	// Per-strategy budget, then an overall cap: three independent 120s budgets
	// would let a genuinely broken container hang the suite for six minutes.
	const (
		perStrategyTimeout = 120 * time.Second
		overallDeadline    = 180 * time.Second
	)

	return wait.ForAll(
		wait.ForListeningPort("27017/tcp"),
		wait.ForLog("Waiting for connections"),
		wait.ForExec([]string{
			"mongosh",
			"--quiet",
			"--username", rootUser,
			"--password", rootPass,
			"--authenticationDatabase", "admin",
			"--eval", "db.adminCommand({ping: 1})",
		}).
			// Polls are sequential and mongosh is a ~1.5s process, so the
			// interval is pure dead time between attempts rather than a guard
			// against overlapping execs. Measured cost of this strategy is
			// ~8s per container, nearly all of it the initdb tail the suite
			// used to race — keep the gap short so the fixed part is small.
			WithPollInterval(250*time.Millisecond).
			WithStartupTimeout(perStrategyTimeout),
	).
		WithStartupTimeoutDefault(perStrategyTimeout).
		WithDeadline(overallDeadline)
}

// startMongoContainer starts a container, retrying a start that failed rather
// than a container that came up and misbehaved.
//
// The mongo image's entrypoint runs a temporary mongod on 27017 for initdb and
// then restarts the real one on the same port. On a loaded daemon the first
// socket is occasionally not released in time and the second bind dies with
// "Address already in use", killing the container before it ever serves a
// client. That is a property of the machine, not of the proxy, and the suite is
// supposed to distinguish those — so give the container another go instead of
// reporting a red test.
//
// Only container *startup* is retried. Once a container is up, every failure
// downstream is the test's own verdict and is left alone.
func startMongoContainer(
	ctx context.Context,
	t *testing.T,
	req testcontainers.ContainerRequest,
	image string,
) testcontainers.Container {
	t.Helper()

	const attempts = 3

	var lastErr error

	for attempt := 1; attempt <= attempts; attempt++ {
		c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: req,
			Started:          true,
		})
		if err == nil {
			return c
		}

		lastErr = err

		// GenericContainer can hand back a container alongside the error when
		// it is the wait strategy that gave up; drop it so the retry is clean.
		if c != nil {
			_ = c.Terminate(context.Background())
		}

		t.Logf("mongo container start attempt %d/%d failed, retrying: %v", attempt, attempts, err)
	}

	require.NoError(t, lastErr, "start mongo container (%s) after %d attempts", image, attempts)

	return nil
}

// runMongoContainer starts a MongoDB container with root credentials and
// returns its bound host/port.
func runMongoContainer(ctx context.Context, t *testing.T, image string) (testcontainers.Container, string, int) {
	t.Helper()

	return runMongoContainerWith(ctx, t, image, false)
}

// runMongoContainerWith optionally starts mongod in preferTLS mode with a
// generated certificate, so a single container answers both an encrypted and a
// plaintext client — which is what an opportunistic ssl_mode needs to be tested
// against.
func runMongoContainerWith(
	ctx context.Context,
	t *testing.T,
	image string,
	withTLS bool,
) (testcontainers.Container, string, int) {
	t.Helper()

	req := testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{"27017/tcp"},
		Env: map[string]string{
			"MONGO_INITDB_ROOT_USERNAME": rootUser,
			"MONGO_INITDB_ROOT_PASSWORD": rootPass,
		},
		WaitingFor: mongoWaitStrategy(),
	}

	if withTLS {
		certPEM, keyPEM := mongoTestCertKey(t)

		req.Files = []testcontainers.ContainerFile{
			{
				// mongod wants certificate and key in one file.
				Reader:            bytes.NewReader(append(append([]byte{}, certPEM...), keyPEM...)),
				ContainerFilePath: "/etc/mongo-test.pem",
				FileMode:          0o644,
			},
			{
				// Self-signed, so the certificate is its own chain of trust.
				// mongod refuses to start with TLS and no --tlsCAFile
				// (SERVER-72839), even when it never verifies a client.
				Reader:            bytes.NewReader(certPEM),
				ContainerFilePath: "/etc/mongo-ca.pem",
				FileMode:          0o644,
			},
		}
		req.Cmd = []string{
			"mongod",
			"--bind_ip_all",
			// preferTLS, not requireTLS: one container has to answer both an
			// encrypted and a plaintext client for the ssl_mode cases to be
			// comparable against the same upstream.
			"--tlsMode", "preferTLS",
			"--tlsCertificateKeyFile", "/etc/mongo-test.pem",
			"--tlsCAFile", "/etc/mongo-ca.pem",
			"--tlsAllowConnectionsWithoutCertificates",
		}
	}

	c := startMongoContainer(ctx, t, req, image)

	host, err := c.Host(ctx)
	require.NoError(t, err)

	port, err := c.MappedPort(ctx, "27017")
	require.NoError(t, err)

	t.Logf("Mongo container ready: image=%s host=%s port=%s", image, host, port.Port())

	return c, host, int(port.Num())
}

type fixture struct {
	t         *testing.T
	store     *store.Store
	proxy     *Server
	proxyAddr string
	user      *store.User
	dbUID     string
	encKey    []byte
	// upstreamHost/upstreamPort address the mongod container directly, so a
	// test can ask the *server* what it saw rather than trusting the proxy's
	// own account of it.
	upstreamHost string
	upstreamPort int
}

func setupFixture(ctx context.Context, t *testing.T) *fixture {
	t.Helper()

	return setupFixtureWithDumpDir(ctx, t, "")
}

func setupFixtureWithDumpDir(ctx context.Context, t *testing.T, dumpDir string) *fixture {
	t.Helper()

	return setupFixtureWith(ctx, t, dumpDir, "disable", false)
}

// setupFixtureWithSSLMode builds the fixture against a TLS-capable upstream and
// a specific ssl_mode on the server row — the two variables the upstream-TLS
// tests turn.
func setupFixtureWithSSLMode(ctx context.Context, t *testing.T, sslMode string) *fixture {
	t.Helper()

	return setupFixtureWith(ctx, t, "", sslMode, true)
}

func setupFixtureWith(ctx context.Context, t *testing.T, dumpDir, sslMode string, upstreamTLS bool) *fixture {
	t.Helper()

	upstream, upstreamHost, upstreamPort := runMongoContainerWith(ctx, t, mongoImage(), upstreamTLS)
	t.Cleanup(func() { _ = upstream.Terminate(context.Background()) })

	pgContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:15-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_DB":       "dbbat_test",
				"POSTGRES_USER":     "test",
				"POSTGRES_PASSWORD": "test",
			},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background()) })

	pgHost, _ := pgContainer.Host(ctx)
	pgPort, _ := pgContainer.MappedPort(ctx, "5432")
	pgDSN := fmt.Sprintf("postgres://test:test@%s:%s/dbbat_test?sslmode=disable", pgHost, pgPort.Port())

	encKey := make([]byte, 32)
	for i := range encKey {
		encKey[i] = byte(i + 1)
	}

	// The encryption key also seeds the audit/query chain key, as it does in a
	// served process: without it ChainEnabled is false and nothing is chained.
	dataStore, err := store.New(ctx, pgDSN, store.Options{EncryptionKey: encKey})
	require.NoError(t, err)
	t.Cleanup(func() { dataStore.Close() })
	require.NoError(t, dataStore.Migrate(ctx))

	hash, err := crypto.HashPassword(fixturePass)
	require.NoError(t, err)

	user, err := dataStore.CreateUser(ctx, fixtureUser, hash, []string{"connector"})
	require.NoError(t, err)

	db, err := dataStore.CreateServer(ctx, &store.Server{
		Name:         testDBName,
		Host:         upstreamHost,
		Port:         upstreamPort,
		DatabaseName: testDBName,
		Username:     rootUser,
		Password:     rootPass,
		Protocol:     store.ProtocolMongoDB,
		SSLMode:      sslMode,
	}, encKey)
	require.NoError(t, err)

	_, err = testsupport.CreateGrantWithControls(ctx, t, dataStore, user.UID, db.UID, []string{})
	require.NoError(t, err)

	queryStorage := config.QueryStorageConfig{StoreResults: true, MaxResultRows: 1000, MaxResultBytes: 1 * 1024 * 1024}

	dumpCfg := config.DumpConfig{}
	if dumpDir != "" {
		dumpCfg = config.DumpConfig{Dir: dumpDir, MaxSize: config.DefaultDumpMaxSize}
	}

	proxy, err := NewServer(dataStore, encKey, queryStorage, dumpCfg, nil, config.MongoConfig{}, slog.Default())
	require.NoError(t, err)

	go func() { _ = proxy.Start("127.0.0.1:0") }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = proxy.Shutdown(shutdownCtx)
	})

	require.Eventually(t, func() bool { return proxy.Addr() != nil }, 2*time.Second, 50*time.Millisecond, "proxy never started listening")

	return &fixture{
		t:            t,
		store:        dataStore,
		proxy:        proxy,
		proxyAddr:    proxy.Addr().String(),
		user:         user,
		dbUID:        db.UID.String(),
		encKey:       encKey,
		upstreamHost: upstreamHost,
		upstreamPort: upstreamPort,
	}
}

// dialThrough connects the official Go driver through the proxy using SASL
// PLAIN over TLS with skip-verify.
func (f *fixture) dialThrough(username, password string) *mongo.Client {
	f.t.Helper()

	opts := options.Client().
		SetHosts([]string{f.proxyAddr}).
		SetAuth(options.Credential{
			AuthMechanism: "PLAIN",
			AuthSource:    testDBName,
			Username:      username,
			Password:      password,
		}).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}). //nolint:gosec // self-signed proxy cert
		SetDirect(true).
		SetServerSelectionTimeout(8 * time.Second).
		SetTimeout(10 * time.Second)

	client, err := mongo.Connect(opts)
	require.NoError(f.t, err)

	return client
}

// dialThroughSCRAM connects with the driver-default auth mechanism (no explicit
// PLAIN), so the driver negotiates SCRAM-SHA-256 via the hello saslSupportedMechs
// probe — exercising the stored-verifier path (item 1).
func (f *fixture) dialThroughSCRAM(username, password string) *mongo.Client {
	f.t.Helper()

	opts := options.Client().
		SetHosts([]string{f.proxyAddr}).
		SetAuth(options.Credential{
			AuthSource: testDBName,
			Username:   username,
			Password:   password,
		}).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}). //nolint:gosec // self-signed proxy cert
		SetDirect(true).
		SetServerSelectionTimeout(8 * time.Second).
		SetTimeout(10 * time.Second)

	client, err := mongo.Connect(opts)
	require.NoError(f.t, err)

	return client
}

func (f *fixture) replaceGrant(ctx context.Context, controls []string) {
	f.t.Helper()

	grants, err := f.store.ListGrants(ctx, store.GrantFilter{ActiveOnly: true})
	require.NoError(f.t, err)

	for _, g := range grants {
		require.NoError(f.t, f.store.RevokeGrant(ctx, g.UID, f.user.UID))
	}

	dbUID, err := uuid.Parse(f.dbUID)
	require.NoError(f.t, err)

	_, err = testsupport.CreateGrantWithControls(ctx, f.t, f.store, f.user.UID, dbUID, controls)
	require.NoError(f.t, err)
}

// ---------- Tests ----------

// TestIntegration_ProxyAuth_Password connects and pings through the proxy with
// a dbbat password. The Go driver's SDAM also opens monitoring connections that
// never authenticate — exercising the pre-auth path automatically.
func TestIntegration_ProxyAuth_Password(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(t, client.Ping(ctx, nil))
}

// TestIntegration_ConnectDiagnostics runs, through the proxy and under a
// read_only grant, the diagnostics mongosh issues on connect plus its
// db.version() (buildInfo), against a real mongod: the narrowed getLog and
// getParameter forms still answer. The server-wide forms and a post-auth
// saslStart are refused by dbbat.
func TestIntegration_ConnectDiagnostics(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)
	f.replaceGrant(ctx, []string{"read_only"})

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	admin := client.Database("admin")

	for _, cmd := range []bson.D{
		{{Key: "buildInfo", Value: 1}},
		{{Key: "connectionStatus", Value: 1}},
		{{Key: "getLog", Value: "startupWarnings"}},
		{{Key: "getParameter", Value: 1}, {Key: "featureCompatibilityVersion", Value: 1}},
		{{Key: "hostInfo", Value: 1}},
	} {
		require.NoError(t, admin.RunCommand(ctx, cmd).Err(), "%v", cmd)
	}

	var build bson.M
	require.NoError(t, client.Database(testDBName).RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&build))
	assert.NotEmpty(t, build["version"])

	for _, cmd := range []bson.D{
		{{Key: "getLog", Value: "global"}},
		{{Key: "getParameter", Value: "*"}},
		{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: "PLAIN"}, {Key: "payload", Value: bson.Binary{Data: []byte("\x00root\x00guess")}}},
	} {
		err := admin.RunCommand(ctx, cmd).Err()
		require.Error(t, err, "%v", cmd)
		assert.Contains(t, err.Error(), "dbbat:", "%v", cmd)
	}
}

// TestIntegration_Mongosh_ReadOnly runs the real mongosh (the mongo image's own
// binary, in docker, so it is skipped without docker) through the proxy under a
// read_only grant: the connect handshake, the startup diagnostics and
// db.version() must all work, and no command mongosh sends is refused by the
// getParameter/getLog restrictions.
func TestIntegration_Mongosh_ReadOnly(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}

	ctx := context.Background()
	f := setupFixture(ctx, t)
	f.replaceGrant(ctx, []string{"read_only"})

	_, port, err := net.SplitHostPort(f.proxyAddr)
	require.NoError(t, err)

	// The proxy listens on 127.0.0.1 only. On Linux (CI) the container shares
	// the host network to reach it; host.docker.internal resolves to the bridge
	// gateway there, where nothing listens. Docker Desktop (macOS) forwards
	// host.docker.internal to the host loopback.
	host := "host.docker.internal"
	netArgs := []string{"--add-host=host.docker.internal:host-gateway"}
	if runtime.GOOS == "linux" {
		host = "127.0.0.1"
		netArgs = []string{"--network=host"}
	}

	uri := fmt.Sprintf("mongodb://%s:%s@%s/%s?authMechanism=PLAIN&authSource=%s&tls=true&tlsAllowInvalidCertificates=true&directConnection=true",
		fixtureUser, fixturePass, net.JoinHostPort(host, port), testDBName, testDBName)

	tctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	//nolint:gosec // fixed arguments, test-only credentials
	args := append([]string{"run", "--rm"}, netArgs...)
	args = append(args, mongoImage(),
		"mongosh", uri, "--quiet", "--eval", "print('VERSION=' + db.version()); db.runCommand({ping: 1})")
	cmd := exec.CommandContext(tctx, "docker", args...)
	out, err := cmd.CombinedOutput()
	t.Logf("mongosh output:\n%s", out)
	require.NoError(t, err)
	assert.Contains(t, string(out), "VERSION=")

	time.Sleep(400 * time.Millisecond)

	queries, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 200})
	require.NoError(t, err)

	for i := range queries {
		t.Logf("recorded: %q err=%v", queries[i].SQLText, queries[i].Error)
		// Two probes mongosh expects to fail and swallows: getParameter "foo"
		// (a deliberately unknown name) and the atlas-local detection aggregate
		// on admin.atlascli. Anything else refused is a missing allowlist entry.
		if queries[i].Error != nil &&
			!strings.HasPrefix(queries[i].SQLText, `getParameter {"getParameter":"foo"`) &&
			!strings.HasPrefix(queries[i].SQLText, `aggregate {"aggregate":"atlascli"`) {
			assert.Fail(t, "mongosh command refused", "%s: %s", queries[i].SQLText, *queries[i].Error)
		}
	}
}

// TestIntegration_ProxyAuth_APIKey authenticates with a dbb_ API key as the
// password.
func TestIntegration_ProxyAuth_APIKey(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	_, plainKey, err := f.store.CreateAPIKey(ctx, f.user.UID, "test-key", nil, f.encKey)
	require.NoError(t, err)

	client := f.dialThrough(fixtureUser, plainKey)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(t, client.Ping(ctx, nil))
}

// TestIntegration_WrongPassword surfaces AuthenticationFailed (code 18).
func TestIntegration_WrongPassword(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, "wrongpassword")
	defer func() { _ = client.Disconnect(ctx) }()

	err := client.Ping(ctx, nil)
	require.Error(t, err, "wrong password must fail")
	assert.Contains(t, strings.ToLower(err.Error()), "auth")
}

// TestIntegration_FindInsert verifies a write + read round-trip through the
// proxy and that the query log + result rows are captured.
func TestIntegration_FindInsert(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	coll := client.Database(testDBName).Collection("widgets")

	_, err := coll.InsertOne(ctx, bson.D{{Key: "name", Value: "gadget"}, {Key: "qty", Value: 7}})
	require.NoError(t, err)

	var got bson.M
	require.NoError(t, coll.FindOne(ctx, bson.D{{Key: "name", Value: "gadget"}}).Decode(&got))
	assert.Equal(t, "gadget", got["name"])

	time.Sleep(400 * time.Millisecond)

	queries, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 100})
	require.NoError(t, err)

	var sawInsert, sawFind bool
	var findUID string
	for i := range queries {
		if strings.HasPrefix(queries[i].SQLText, "insert ") {
			sawInsert = true
		}
		if strings.HasPrefix(queries[i].SQLText, "find ") {
			sawFind = true
			findUID = queries[i].UID.String()
		}
	}

	assert.True(t, sawInsert, "insert should be logged")
	assert.True(t, sawFind, "find should be logged")

	if findUID != "" {
		uid, _ := uuid.Parse(findUID)
		rows, err := f.store.GetQueryRows(ctx, uid, "", 10)
		require.NoError(t, err)
		assert.NotEmpty(t, rows.Rows, "find should capture cursor rows")
	}
}

// TestIntegration_ReadOnlyGrant_BlocksWrite verifies a read_only grant rejects
// an insert at the proxy.
func TestIntegration_ReadOnlyGrant_BlocksWrite(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)
	f.replaceGrant(ctx, []string{"read_only"})

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	// A read still works.
	require.NoError(t, client.Ping(ctx, nil))

	_, err := client.Database(testDBName).Collection("widgets").
		InsertOne(ctx, bson.D{{Key: "x", Value: 1}})
	require.Error(t, err, "insert must be refused under read-only grant")
}

// TestIntegration_BlockDDL_BlocksCreateIndex verifies block_ddl rejects
// createIndexes.
func TestIntegration_BlockDDL_BlocksCreateIndex(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)
	f.replaceGrant(ctx, []string{"block_ddl"})

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	_, err := client.Database(testDBName).Collection("widgets").Indexes().
		CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "name", Value: 1}}})
	require.Error(t, err, "createIndexes must be refused under block_ddl grant")
}

// TestIntegration_DBViolation_Denied verifies a command against a disallowed
// database (local) is denied.
func TestIntegration_DBViolation_Denied(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	err := client.Database("local").Collection("startup_log").
		FindOne(ctx, bson.D{}).Err()
	require.Error(t, err, "access to the local database must be denied")
}

// TestIntegration_MergeIntoOtherDatabase_Denied verifies that an aggregate
// whose $merge names a foreign target database is refused even under a
// full-write grant, while the same pipeline targeting the session's own
// database still runs. The message's $db is the granted database in both cases,
// so only the stage's own db distinguishes them.
func TestIntegration_MergeIntoOtherDatabase_Denied(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	src := client.Database(testDBName).Collection("widgets")

	cursor, err := src.Aggregate(ctx, mongo.Pipeline{
		bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{
			{Key: "db", Value: "otherdb"},
			{Key: "coll", Value: "stolen"},
		}}}}},
	})
	require.Error(t, err, "$merge into a foreign database must be refused")

	if cursor != nil {
		_ = cursor.Close(ctx)
	}

	// The same shape aimed at the granted database is ordinary traffic.
	ownCursor, err := src.Aggregate(ctx, mongo.Pipeline{
		bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{
			{Key: "db", Value: testDBName},
			{Key: "coll", Value: "widgets_copy"},
		}}}}},
	})
	require.NoError(t, err, "$merge into the session's own database must still work")
	require.NoError(t, ownCursor.Close(ctx))
}

// TestIntegration_SessionDump verifies a per-connection dump file is written.
func TestIntegration_SessionDump(t *testing.T) {
	ctx := context.Background()
	dumpDir := t.TempDir()
	f := setupFixtureWithDumpDir(ctx, t, dumpDir)

	client := f.dialThrough(fixtureUser, fixturePass)
	require.NoError(t, client.Ping(ctx, nil))
	_, err := client.Database(testDBName).Collection("widgets").InsertOne(ctx, bson.D{{Key: "a", Value: 1}})
	require.NoError(t, err)
	require.NoError(t, client.Disconnect(ctx))

	time.Sleep(400 * time.Millisecond)

	entries, err := os.ReadDir(dumpDir)
	require.NoError(t, err)

	var dumpFile string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pcapng") {
			dumpFile = filepath.Join(dumpDir, e.Name())

			break
		}
	}

	require.NotEmpty(t, dumpFile, "expected a .pcapng file in %s", dumpDir)

	stat, err := os.Stat(dumpFile)
	require.NoError(t, err)
	assert.Greater(t, stat.Size(), int64(0), "dump file should not be empty")
}

// TestIntegration_RevocationKillsSession verifies revoking the grant mid-session
// tears the live connection down (the watchdog force-closes both conns).
func TestIntegration_RevocationKillsSession(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	coll := client.Database(testDBName).Collection("widgets")
	_, err := coll.InsertOne(ctx, bson.D{{Key: "before", Value: 1}})
	require.NoError(t, err)

	// Revoke like the API does: mark revoked + signal the live-session registry.
	grants, err := f.store.ListGrants(ctx, store.GrantFilter{ActiveOnly: true})
	require.NoError(t, err)
	for _, g := range grants {
		require.NoError(t, f.store.RevokeGrant(ctx, g.UID, f.user.UID))
		f.store.Revocations().Revoke(g.UID)
	}

	// The watchdog closes the conns within a poll interval; the next op fails.
	require.Eventually(t, func() bool {
		_, e := coll.InsertOne(ctx, bson.D{{Key: "after", Value: 2}})

		return e != nil
	}, 5*time.Second, 200*time.Millisecond, "revoked session should be torn down")
}

// TestIntegration_SCRAMAuth authenticates with the driver-default mechanism,
// which negotiates SCRAM-SHA-256 from the stored verifier (item 1) — no
// authMechanism=PLAIN and no cleartext password on the wire.
func TestIntegration_SCRAMAuth(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	// Store the SCRAM verifier the way an API password-set would.
	require.NoError(t, f.store.SetUserMongoVerifier(ctx, f.user.UID, fixturePass, f.encKey))

	client := f.dialThroughSCRAM(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(t, client.Ping(ctx, nil))

	_, err := client.Database(testDBName).Collection("scram").
		InsertOne(ctx, bson.D{{Key: "via", Value: "scram"}})
	require.NoError(t, err, "SCRAM-authenticated write should succeed")
}

// TestIntegration_SCRAMWrongPassword confirms a bad password fails the SCRAM
// proof (the verifier path rejects it just like PLAIN).
func TestIntegration_SCRAMWrongPassword(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	require.NoError(t, f.store.SetUserMongoVerifier(ctx, f.user.UID, fixturePass, f.encKey))

	client := f.dialThroughSCRAM(fixtureUser, "not-the-password")
	defer func() { _ = client.Disconnect(ctx) }()

	require.Error(t, client.Ping(ctx, nil), "wrong SCRAM password must fail")
}

// TestIntegration_UnacknowledgedWrite exercises the w:0 / moreToCome path: an
// unacknowledged insert produces no server reply, yet is logged immediately and
// the data still lands upstream (item 7).
func TestIntegration_UnacknowledgedWrite(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	unack := client.Database(testDBName).
		Collection("unack", options.Collection().SetWriteConcern(writeconcern.Unacknowledged()))

	// A w:0 insert sets moreToCome and expects no reply; it must return promptly
	// without blocking on a response that never comes.
	_, err := unack.InsertOne(ctx, bson.D{{Key: "fire", Value: "forget"}})
	require.NoError(t, err, "unacknowledged insert should not error")

	// The moreToCome path records the insert without waiting for a reply.
	require.Eventually(t, func() bool {
		queries, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 200})
		if err != nil {
			return false
		}

		for i := range queries {
			if strings.HasPrefix(queries[i].SQLText, "insert ") &&
				strings.Contains(queries[i].SQLText, "unack") {
				return true
			}
		}

		return false
	}, 3*time.Second, 100*time.Millisecond, "unacknowledged insert should be logged")

	// And the document must actually have landed upstream (acknowledged read).
	require.Eventually(t, func() bool {
		var got bson.M

		return client.Database(testDBName).Collection("unack").
			FindOne(ctx, bson.D{{Key: "fire", Value: "forget"}}).Decode(&got) == nil
	}, 3*time.Second, 100*time.Millisecond, "unacknowledged write should reach upstream")
}

// TestIntegration_ListDatabasesFiltered verifies listDatabases is allowed but
// filtered to the grant's database (item 5) — no cluster-wide disclosure.
func TestIntegration_ListDatabasesFiltered(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	// Materialize the target database so it appears in listDatabases.
	_, err := client.Database(testDBName).Collection("seed").
		InsertOne(ctx, bson.D{{Key: "x", Value: 1}})
	require.NoError(t, err)

	names, err := client.ListDatabaseNames(ctx, bson.D{})
	require.NoError(t, err)
	assert.Equal(t, []string{testDBName}, names, "listDatabases must be filtered to the grant database")
}

// TestIntegration_Compression connects with zlib wire compression enabled and
// verifies a full round-trip works through the proxy's OP_COMPRESSED handling
// (item 4).
func TestIntegration_Compression(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	opts := options.Client().
		SetHosts([]string{f.proxyAddr}).
		SetAuth(options.Credential{
			AuthMechanism: "PLAIN",
			AuthSource:    testDBName,
			Username:      fixtureUser,
			Password:      fixturePass,
		}).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}). //nolint:gosec // self-signed proxy cert
		SetDirect(true).
		SetCompressors([]string{"zlib"}).
		SetServerSelectionTimeout(8 * time.Second).
		SetTimeout(10 * time.Second)

	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(t, client.Ping(ctx, nil))

	coll := client.Database(testDBName).Collection("compressed")
	_, err = coll.InsertOne(ctx, bson.D{{Key: "payload", Value: strings.Repeat("dbbat-", 512)}})
	require.NoError(t, err)

	var got bson.M
	require.NoError(t, coll.FindOne(ctx, bson.D{}).Decode(&got))
	assert.Contains(t, got["payload"], "dbbat-")
}

// TestIntegration_GetMoreLineage forces a paged result (batchSize < result set)
// and asserts the getMore batches are linked back to the originating find cursor
// in the query log (item 6).
func TestIntegration_GetMoreLineage(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	coll := client.Database(testDBName).Collection("paged")
	for i := 0; i < 5; i++ {
		_, err := coll.InsertOne(ctx, bson.D{{Key: "i", Value: i}})
		require.NoError(t, err)
	}

	cur, err := coll.Find(ctx, bson.D{}, options.Find().SetBatchSize(2))
	require.NoError(t, err)

	var all []bson.M
	require.NoError(t, cur.All(ctx, &all))
	assert.Len(t, all, 5)

	require.Eventually(t, func() bool {
		queries, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 200})
		if err != nil {
			return false
		}

		for i := range queries {
			if !strings.HasPrefix(queries[i].SQLText, "getMore ") || queries[i].Parameters == nil {
				continue
			}

			for _, v := range queries[i].Parameters.Values {
				if strings.HasPrefix(v, "cursor_origin=find") {
					return true
				}
			}
		}

		return false
	}, 3*time.Second, 100*time.Millisecond, "getMore should be linked to its originating find cursor")
}

// mongoTestCertKey generates a throwaway self-signed certificate and its key,
// PEM-encoded separately so the caller can build both the combined
// certificate-key file and the CA file mongod insists on.
func mongoTestCertKey(t *testing.T) ([]byte, []byte) {
	t.Helper()

	const rsaBits = 2048

	priv, err := rsa.GenerateKey(rand.Reader, rsaBits)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dbbat-test-mongo"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	var certPEM, keyPEM bytes.Buffer
	require.NoError(t, pem.Encode(&certPEM, &pem.Block{Type: "CERTIFICATE", Bytes: der}))
	require.NoError(t, pem.Encode(&keyPEM, &pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv),
	}))

	return certPEM.Bytes(), keyPEM.Bytes()
}

// assertRecordedUpstreamTLS checks that the session wrote down which way it
// went. Under an opportunistic ssl_mode this row is the only place inside dbbat
// where the answer exists — but it is dbbat's own account of it, so every test
// below pairs it with upstreamTLSHandshakes, which asks the server.
func (f *fixture) assertRecordedUpstreamTLS(ctx context.Context, want bool) {
	f.t.Helper()

	require.Eventually(f.t, func() bool {
		conns, err := f.store.ListConnections(ctx, store.ConnectionFilter{Limit: 10})

		return err == nil && len(conns) > 0 && conns[0].UpstreamTLS == want
	}, 10*time.Second, 200*time.Millisecond, "connections.upstream_tls should be %v", want)
}

// upstreamTLSHandshakes asks mongod how many TLS connections it has accepted so
// far, summed over the protocol versions it counts separately.
//
// MongoDB has no per-connection "am I encrypted?" command — connectionStatus
// reports auth only, and $currentOp carries client metadata but not transport
// state — so serverStatus().transportSecurity, a cumulative per-TLS-version
// counter, is the server-side signal available. Reading it either side of a
// proxied session turns it into a per-session answer: the delta is how many TLS
// connections *that session* caused.
//
// The read itself goes straight to the container in plaintext, bypassing dbbat,
// so it never perturbs the counter it is measuring.
func (f *fixture) upstreamTLSHandshakes(ctx context.Context) int64 {
	f.t.Helper()

	client, err := mongo.Connect(options.Client().
		SetHosts([]string{net.JoinHostPort(f.upstreamHost, strconv.Itoa(f.upstreamPort))}).
		SetDirect(true).
		SetServerSelectionTimeout(10 * time.Second).
		SetAuth(options.Credential{Username: rootUser, Password: rootPass, AuthSource: "admin"}))
	require.NoError(f.t, err)

	defer func() { _ = client.Disconnect(context.WithoutCancel(ctx)) }()

	var status bson.Raw
	require.NoError(f.t, client.Database("admin").
		RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&status))

	section, err := status.LookupErr("transportSecurity")
	require.NoError(f.t, err, "mongod did not report serverStatus().transportSecurity")

	counters, ok := section.DocumentOK()
	require.True(f.t, ok, "serverStatus().transportSecurity is not a document")

	var total int64

	// The counters are 64-bit, but a fresh server reports small values that the
	// driver may hand back as int32 — accept both rather than silently reading
	// every version as zero.
	for _, version := range []string{"1.0", "1.1", "1.2", "1.3"} {
		value, lookupErr := counters.LookupErr(version)
		if lookupErr != nil {
			continue
		}

		if n, ok := value.Int64OK(); ok {
			total += n

			continue
		}

		if n, ok := value.Int32OK(); ok {
			total += int64(n)
		}
	}

	return total
}

// assertUpstreamEncryption runs connect through the proxy and asserts, from both
// ends, whether that session's upstream leg was encrypted: the server's own TLS
// handshake counter, and the row dbbat wrote. They must agree — a mismatch means
// dbbat is reporting an encryption state it did not achieve.
func (f *fixture) assertUpstreamEncryption(ctx context.Context, wantTLS bool) {
	f.t.Helper()

	before := f.upstreamTLSHandshakes(ctx)

	client := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(f.t, client.Ping(ctx, nil))

	after := f.upstreamTLSHandshakes(ctx)

	if wantTLS {
		assert.Greater(f.t, after, before,
			"mongod should have counted a TLS handshake for the proxied session")
	} else {
		assert.Equal(f.t, before, after,
			"mongod counted a TLS handshake for a session that should have stayed plaintext")
	}

	f.assertRecordedUpstreamTLS(ctx, wantTLS)
}

// TestIntegration_UpstreamTLS_Prefer is the behavior this proxy did not have
// before the upstream-connect paths were unified: MongoDB cannot negotiate
// encryption in band, so prefer means "try the TLS handshake first". Against a
// preferTLS mongod it must actually encrypt, and record that it did.
func TestIntegration_UpstreamTLS_Prefer(t *testing.T) {
	ctx := context.Background()
	f := setupFixtureWithSSLMode(ctx, t, "prefer")

	f.assertUpstreamEncryption(ctx, true)
}

// TestIntegration_UpstreamTLS_Require pins the mandatory mode against the same
// upstream.
func TestIntegration_UpstreamTLS_Require(t *testing.T) {
	ctx := context.Background()
	f := setupFixtureWithSSLMode(ctx, t, "require")

	f.assertUpstreamEncryption(ctx, true)
}

// TestIntegration_UpstreamTLS_Disable is the counterpart: against the very same
// TLS-capable upstream, disable must stay in the clear — a preferTLS mongod
// accepts both, so a silent upgrade would go unnoticed without this case.
func TestIntegration_UpstreamTLS_Disable(t *testing.T) {
	ctx := context.Background()
	f := setupFixtureWithSSLMode(ctx, t, "disable")

	f.assertUpstreamEncryption(ctx, false)
}

// TestIntegration_MCPExecutesThroughTheProxy is the MongoDB half of the MCP
// phase-2 spec.
//
// Two things here are MongoDB-specific and would go unnoticed anywhere else.
// First, the loopback leg is the only one that is *not* plaintext: this
// listener terminates TLS and SASL PLAIN carries the key inside it, so the
// client has to accept the proxy's self-signed certificate. Second, `sql`
// carries `<command> <extended JSON>` — the same text the proxy renders into
// /queries — instead of SQL, which is what keeps an operator's approval
// patterns meaning one thing.
func TestIntegration_MCPExecutesThroughTheProxy(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	// Seed through an ordinary client so the MCP reads below have something to
	// find, and so the fixture data does not depend on the path under test.
	seed := f.dialThrough(fixtureUser, fixturePass)
	defer func() { _ = seed.Disconnect(ctx) }()

	coll := seed.Database(testDBName).Collection("widgets")
	_, err := coll.InsertMany(ctx, []any{
		bson.D{{Key: "name", Value: "gadget"}, {Key: "qty", Value: 7}},
		bson.D{{Key: "name", Value: "sprocket"}, {Key: "qty", Value: 3}},
		bson.D{{Key: "name", Value: "widget"}, {Key: "qty", Value: 11}},
	})
	require.NoError(t, err)

	_, plainKey, err := f.store.CreateAPIKey(ctx, f.user.UID, "agent key", nil, f.encKey)
	require.NoError(t, err)

	executor := mcp.NewLoopbackExecutor(mcp.LoopbackListeners{MongoDB: f.proxyAddr})

	run := func(statement string, maxRows int) (*mcp.QueryResult, error) {
		return executor.Execute(ctx, mcp.ExecRequest{
			Protocol: store.ProtocolMongoDB,
			// authSource carries the dbbat entry's name; the command's own $db
			// has to name the database as the upstream knows it.
			Database:         testDBName,
			UpstreamDatabase: testDBName,
			Username:         fixtureUser,
			APIKey:           plainKey,
			SQL:              statement,
			MaxRows:          maxRows,
		})
	}

	// A cursor-returning command: rows come from the cursor, not from the
	// reply's firstBatch, so a collection larger than one batch still works.
	result, err := run(`find {"find":"widgets","sort":{"qty":1}}`, 100)
	require.NoError(t, err)
	require.Len(t, result.Rows, 3)
	assert.False(t, result.Truncated)
	assert.Contains(t, result.Columns, "name")
	assert.Equal(t, "sprocket", result.Rows[0]["name"])
	// An ObjectID must reach the agent as hex it can quote back, not as bytes.
	assert.IsType(t, "", result.Rows[0]["_id"])

	// The cap is applied while the cursor is read.
	capped, err := run(`find {"find":"widgets","sort":{"qty":1}}`, 2)
	require.NoError(t, err)
	assert.Len(t, capped.Rows, 2)
	assert.True(t, capped.Truncated)

	// A command that answers with a single document comes back as one row, and
	// a write reports `n` as rows-affected.
	written, err := run(
		`insert {"insert":"widgets","documents":[{"name":"bolt","qty":1}]}`, 10)
	require.NoError(t, err)
	require.NotNil(t, written.RowsAffected)
	assert.Equal(t, int64(1), *written.RowsAffected)

	// The `describe` tool's own command, and the collection name really is a
	// value inside the document rather than concatenated text.
	listed, err := run(`listCollections {"listCollections":1,"nameOnly":true}`, 100)
	require.NoError(t, err)

	names := make([]string, 0, len(listed.Rows))
	for _, row := range listed.Rows {
		if name, ok := row["name"].(string); ok {
			names = append(names, name)
		}
	}

	assert.Contains(t, names, "widgets")

	// A malformed statement is an agent-fixable error, not a connection.
	_, err = run("SELECT * FROM widgets", 10)
	require.ErrorIs(t, err, mcp.ErrMongoCommandSyntax)

	// Everything above is in the ordinary query history, rendered the same way
	// a mongosh session's commands are.
	require.Eventually(t, func() bool {
		queries, listErr := f.store.ListQueries(ctx, store.QueryFilter{Limit: 100})
		if listErr != nil {
			return false
		}

		for i := range queries {
			if strings.HasPrefix(queries[i].SQLText, "find ") &&
				strings.Contains(queries[i].SQLText, `"widgets"`) {
				return true
			}
		}

		return false
	}, 30*time.Second, 200*time.Millisecond, "an agent's command must be logged like any other")

	// And the grant's controls apply, because MCP is a proxy client: a
	// read_only grant refuses a write that arrived over MCP.
	f.replaceGrant(ctx, []string{"read_only"})

	_, err = run(`insert {"insert":"widgets","documents":[{"name":"nope"}]}`, 10)
	require.Error(t, err, "a read-only grant must refuse a write that arrived over MCP")

	remaining, err := coll.CountDocuments(ctx, bson.D{{Key: "name", Value: "nope"}})
	require.NoError(t, err)
	assert.Zero(t, remaining, "a refused write must never reach the upstream")
}

// TestIntegration_UpstreamAppNameCarriesConnectionUID verifies the upstream's
// hello-reported application name carries dbbat's branding and this
// connection's uid (shared.BuildUpstreamName's "c=" field), and that a
// client-declared appName ("mongosh" here) is forwarded via " for $appName"
// instead of the "" dbbat used to send.
func TestIntegration_UpstreamAppNameCarriesConnectionUID(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	opts := options.Client().
		SetHosts([]string{f.proxyAddr}).
		SetAuth(options.Credential{
			AuthMechanism: "PLAIN",
			AuthSource:    testDBName,
			Username:      fixtureUser,
			Password:      fixturePass,
		}).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}). //nolint:gosec // self-signed proxy cert
		SetDirect(true).
		SetAppName("mongosh").
		SetServerSelectionTimeout(8 * time.Second).
		SetTimeout(10 * time.Second)

	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(ctx) }()

	require.NoError(t, client.Ping(ctx, nil))

	// Ask mongod itself, over a direct root connection: currentOp is not on
	// the proxy allowlist, so it cannot go through dbbat. $all includes the
	// idle upstream connection dbbat holds for this session.
	direct := f.dialUpstreamDirect(ctx)

	var result struct {
		Inprog []bson.M `bson:"inprog"`
	}
	require.NoError(t, direct.Database("admin").
		RunCommand(ctx, bson.D{
			{Key: "currentOp", Value: 1},
			{Key: "$all", Value: true},
			{Key: "appName", Value: bson.D{{Key: "$regex", Value: "^dbbat/"}}},
		}).
		Decode(&result))
	require.NotEmpty(t, result.Inprog, "mongod saw no connection whose appName starts with dbbat/")

	appName, _ := result.Inprog[0]["appName"].(string)

	connections, err := f.store.ListConnections(ctx, store.ConnectionFilter{UserID: &f.user.UID})
	require.NoError(t, err)
	require.NotEmpty(t, connections)

	hex := strings.ReplaceAll(connections[0].UID.String(), "-", "")
	wantSuffix := hex[len(hex)-12:]

	assert.True(t, strings.HasPrefix(appName, "dbbat/"), "got %q", appName)
	assert.Contains(t, appName, "@"+fixtureUser+" c="+wantSuffix)
	assert.Contains(t, appName, " for mongosh")
}
