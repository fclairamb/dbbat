//go:build integration

package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gosqlmysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/testsupport"
	"github.com/fclairamb/dbbat/internal/store"
)

const (
	largeRowBytes = 1 << 20 // 1 MiB per row
	largeRowCount = 200     // 200 MiB in all
)

// largeResultSQL returns largeRowCount rows of largeRowBytes each.
var largeResultSQL = fmt.Sprintf(
	"WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) "+
		"SELECT n, REPEAT('x', %d) FROM seq", largeRowCount, largeRowBytes)

// heapPeak samples the process heap until stopped and reports the peak
// HeapInuse above the level it started from. The proxy runs in this process,
// so a result it buffers whole shows up here.
type heapPeak struct {
	base uint64
	peak atomic.Uint64
	stop chan struct{}
	wg   sync.WaitGroup
}

func startHeapPeak() *heapPeak {
	runtime.GC()

	var ms runtime.MemStats

	runtime.ReadMemStats(&ms)

	h := &heapPeak{base: ms.HeapInuse, stop: make(chan struct{})}
	h.peak.Store(ms.HeapInuse)

	h.wg.Add(1)

	go func() {
		defer h.wg.Done()

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				var m runtime.MemStats

				runtime.ReadMemStats(&m)

				if m.HeapInuse > h.peak.Load() {
					h.peak.Store(m.HeapInuse)
				}
			}
		}
	}()

	return h
}

// growth stops sampling and returns the peak growth in bytes.
func (h *heapPeak) growth() uint64 {
	close(h.stop)
	h.wg.Wait()

	if p := h.peak.Load(); p > h.base {
		return p - h.base
	}

	return 0
}

// readLargeResult reads the large result through db and returns how many rows
// arrived and the error that ended it, if any.
func readLargeResult(ctx context.Context, t *testing.T, db *sql.DB) (int, error) {
	t.Helper()

	rows, err := db.QueryContext(ctx, largeResultSQL)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	count := 0

	for rows.Next() {
		var (
			n   int
			val sql.RawBytes
		)

		if err := rows.Scan(&n, &val); err != nil {
			return count, err
		}

		count++
	}

	return count, rows.Err()
}

// A result much larger than anything the proxy should hold goes through with
// the proxy's heap staying far below the result's size.
func testLargeResultStreams(t *testing.T, image string) {
	ctx := context.Background()

	f := setupFixture(ctx, t, image, store.ProtocolMySQL)
	db := f.dialTLS()
	defer db.Close()

	db.SetMaxOpenConns(1)

	var warmup int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 1").Scan(&warmup))

	heap := startHeapPeak()
	count, err := readLargeResult(ctx, t, db)
	growth := heap.growth()

	require.NoError(t, err)
	assert.Equal(t, largeRowCount, count)

	const resultSize = largeRowCount * largeRowBytes

	t.Logf("heap growth while relaying %d MiB: %d MiB", resultSize>>20, growth>>20)
	assert.Less(t, growth, uint64(resultSize/2),
		"the proxy's heap grew by %d MiB on a %d MiB result: it is buffering it", growth>>20, resultSize>>20)
}

func TestIntegration_LargeResultStreams_MySQL(t *testing.T) {
	testLargeResultStreams(t, mysqlImage())
}

func TestIntegration_LargeResultStreams_MariaDB(t *testing.T) {
	testLargeResultStreams(t, mariadbImage())
}

// The first row reaches the client while the upstream is still producing the
// rest: each row costs the upstream 50 ms, and is large enough to leave its
// network buffer on its own.
func TestIntegration_FirstRowBeforeLast(t *testing.T) {
	ctx := context.Background()

	f := setupFixture(ctx, t, mysqlImage(), store.ProtocolMySQL)
	db := f.dialTLS()
	defer db.Close()

	const slowRows = 40

	query := fmt.Sprintf(
		"WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) "+
			"SELECT n, REPEAT('x', 65536), SLEEP(0.05) FROM seq", slowRows)

	started := time.Now()

	rows, err := db.QueryContext(ctx, query)
	require.NoError(t, err)

	defer rows.Close()

	var firstAt time.Duration

	count := 0

	for rows.Next() {
		var (
			n     int
			val   sql.RawBytes
			slept int
		)

		require.NoError(t, rows.Scan(&n, &val, &slept))

		if count == 0 {
			firstAt = time.Since(started)
		}

		count++
	}

	require.NoError(t, rows.Err())

	total := time.Since(started)

	assert.Equal(t, slowRows, count)
	assert.Less(t, firstAt, total/2,
		"first row after %s of %s: the proxy waited for the whole result", firstAt, total)
}

// A 10 MiB transfer quota ends a 200 MiB result after about 10 MiB reached the
// client, without the proxy having pulled the rest from the upstream.
func TestIntegration_ByteQuotaCutsLargeResult(t *testing.T) {
	ctx := context.Background()

	f := setupFixture(ctx, t, mysqlImage(), store.ProtocolMySQL)

	grants, err := f.store.ListGrants(ctx, store.GrantFilter{ActiveOnly: true})
	require.NoError(t, err)

	user, err := f.store.GetUserByUsername(ctx, fixtureUser)
	require.NoError(t, err)

	for _, g := range grants {
		require.NoError(t, f.store.RevokeGrant(ctx, g.UID, user.UID))
	}

	databases, err := f.store.ListServers(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, databases)

	const quota = 10 << 20

	_, err = testsupport.CreateGrantWithControls(ctx, t, f.store, user.UID, databases[0].UID,
		nil, testsupport.WithMaxBytesTransferred(quota))
	require.NoError(t, err)

	db := f.dialTLS()
	defer db.Close()

	heap := startHeapPeak()
	count, err := readLargeResult(ctx, t, db)
	growth := heap.growth()

	require.Error(t, err, "the result went through whole despite a %d MiB quota", quota>>20)

	t.Logf("rows received before the cut: %d; heap growth %d MiB", count, growth>>20)
	assert.LessOrEqual(t, count*largeRowBytes, 2*quota,
		"%d MiB reached the client on a %d MiB quota", count, quota>>20)
	assert.Less(t, growth, uint64(largeRowCount*largeRowBytes/2),
		"the proxy's heap grew by %d MiB: it pulled the result before enforcing the quota", growth>>20)

	require.Eventually(t, func() bool {
		conns, listErr := f.store.ListConnections(ctx, store.ConnectionFilter{})
		if listErr != nil {
			return false
		}

		for i := range conns {
			if conns[i].TerminationReason != nil &&
				*conns[i].TerminationReason == store.TerminationQuotaExceeded {
				return true
			}
		}

		return false
	}, 30*time.Second, 250*time.Millisecond, "no connection row carries termination_reason=quota_exceeded")
}

// Every value reads the same through the proxy as straight from the upstream,
// over both the text and the binary protocol: the streamed relay changes how
// rows travel, not what they say.
func TestIntegration_StreamedValuesMatchUpstream(t *testing.T) {
	ctx := context.Background()

	f := setupFixture(ctx, t, mysqlImage(), store.ProtocolMySQL)

	direct := gosqlmysql.NewConfig()
	direct.User = "root"
	direct.Passwd = "rootpw"
	direct.Net = "tcp"
	direct.Addr = fmt.Sprintf("%s:%d", f.upstreamHost, f.upstreamPort)
	direct.DBName = f.dbName

	upDB := f.openWithConfig(direct)
	defer upDB.Close()

	_, err := upDB.ExecContext(ctx, `CREATE TABLE typed (
		id INT(6) UNSIGNED ZEROFILL PRIMARY KEY,
		d DOUBLE, fl FLOAT, dec_v DECIMAL(12,4),
		dt DATETIME(6), da DATE, ti TIME,
		s VARCHAR(32), b BLOB, j JSON, n INT)`)
	require.NoError(t, err)

	_, err = upDB.ExecContext(ctx, `INSERT INTO typed VALUES
		(42, 1e30, 0.1, 12.3400, '2026-12-07 10:11:12.000123', '2026-12-07', '-12:34:56', 'abc', X'00FF10', '{"a":1}', NULL),
		(7, -0.5, 3.25, -1.0000, '2026-01-01 00:00:00', '1999-12-31', '00:00:00', '', '', 'null', 3)`)
	require.NoError(t, err)

	proxyDB := f.dialTLS()
	defer proxyDB.Close()

	const query = "SELECT * FROM typed WHERE id > ? ORDER BY id"

	read := func(db *sql.DB, args ...any) [][]string {
		var (
			rows *sql.Rows
			qerr error
		)

		if len(args) == 0 {
			rows, qerr = db.QueryContext(ctx, "SELECT * FROM typed WHERE id > 0 ORDER BY id")
		} else {
			rows, qerr = db.QueryContext(ctx, query, args...)
		}

		require.NoError(t, qerr)
		defer rows.Close()

		cols, cerr := rows.Columns()
		require.NoError(t, cerr)

		var out [][]string

		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))

			for i := range vals {
				ptrs[i] = &vals[i]
			}

			require.NoError(t, rows.Scan(ptrs...))

			row := make([]string, len(cols))
			for i, v := range vals {
				row[i] = "NULL"
				if v.Valid {
					row[i] = v.String
				}
			}

			out = append(out, row)
		}

		require.NoError(t, rows.Err())

		return out
	}

	// Text protocol: no arguments, so the driver sends COM_QUERY.
	assert.Equal(t, read(upDB), read(proxyDB), "text protocol rows differ through the proxy")
	// Binary protocol: an argument, so the driver prepares and executes.
	assert.Equal(t, read(upDB, 0), read(proxyDB, 0), "binary protocol rows differ through the proxy")
}
