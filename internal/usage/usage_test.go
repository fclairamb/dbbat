package usage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/version"
)

var errBoom = errors.New("boom")

type fakeSource struct {
	counts store.UsageCounts
	state  store.UsageState
}

func (f fakeSource) GetUsageCounts(context.Context) (store.UsageCounts, error) { return f.counts, nil }

func (f fakeSource) GetUsageState(context.Context) (store.UsageState, error) { return f.state, nil }

func (f fakeSource) ResolveTaggingCached(context.Context) store.Tagging { return store.Tagging{} }

func setVersion(t *testing.T, v string) {
	t.Helper()

	old := version.Version
	version.Version = v

	t.Cleanup(func() { version.Version = old })
}

//nolint:paralleltest // mutates version.Version
func TestEnabled(t *testing.T) {
	setVersion(t, "1.2.3")

	base := func() *config.Config {
		return &config.Config{Usage: config.UsageConfig{URL: config.DefaultUsageURL}}
	}

	on, reason := Enabled(base())
	assert.True(t, on)
	assert.Empty(t, reason)

	cfg := base()
	cfg.Usage.OptOut = true
	_, reason = Enabled(cfg)
	assert.Equal(t, DisabledOptOut, reason)

	for _, mode := range []config.RunMode{config.RunModeTest, config.RunModeDemo} {
		cfg = base()
		cfg.RunMode = mode
		_, reason = Enabled(cfg)
		assert.Equal(t, DisabledRunMode, reason)
	}

	cfg = base()
	cfg.Usage.URL = ""
	_, reason = Enabled(cfg)
	assert.Equal(t, DisabledNoURL, reason)

	setVersion(t, "dev")
	_, reason = Enabled(base())
	assert.Equal(t, DisabledDevBuild, reason)
}

func TestKeepKnown(t *testing.T) {
	t.Parallel()

	got := keepKnown(map[string]int64{"postgresql": 3, "my-own-thing": 2, "other": 1}, knownProtocols)

	assert.Equal(t, int64(3), got["postgresql"])
	assert.Equal(t, int64(0), got["oracle"], "every built-in kind is present, zero included")
	assert.Equal(t, int64(3), got["other"])
	assert.NotContains(t, got, "my-own-thing")
}

//nolint:paralleltest // mutates version.Version
func TestBuildShape(t *testing.T) {
	setVersion(t, "1.2.3")

	installed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	src := fakeSource{
		counts: store.UsageCounts{
			Servers:                 2,
			ServersByProtocol:       map[string]int64{"postgresql": 1, "mongodb": 1},
			StorageServerVersionNum: 160004,
			Instances:               2,
		},
		state: store.UsageState{Identity: &store.UsageIdentity{
			InstallUID: "8c1f0e0e-5d0b-4e55-9c0a-2f6f1f0c7a11", FirstVersion: "1.0.0", FirstInstalledAt: installed,
		}},
	}

	cfg := &config.Config{ListenPG: ":5433", ListenMongo: ":27018", MCP: config.MCPConfig{Enabled: true}}

	report, err := Build(context.Background(), src, cfg)
	require.NoError(t, err)

	body, err := json.Marshal(report)
	require.NoError(t, err)

	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &root))

	keys := make([]string, 0, len(root))
	for k := range root {
		keys = append(keys, k)
	}

	sort.Strings(keys)
	assert.Equal(t, []string{"context", "date", "installUid", "metrics", "schemaVersion", "version"}, keys)

	assert.Equal(t, SchemaVersion, report.SchemaVersion)
	assert.Equal(t, "1.2.3", report.Version)
	assert.Equal(t, int64(16), report.Context.StoragePostgresMajor)
	assert.Equal(t, int64(1), report.Metrics.ServersByProtocol["mongodb"])
	assert.True(t, report.Metrics.Listeners["postgresql"])
	assert.False(t, report.Metrics.Listeners["oracle"])
	assert.True(t, report.Metrics.Features.MCP)
	assert.False(t, report.Metrics.Features.Approvals)
	require.NotNil(t, report.Context.FirstInstalledAt)
	assert.Equal(t, installed, *report.Context.FirstInstalledAt)

	// No identity, no installUid: what the admin endpoint shows when off.
	report, err = Build(context.Background(), fakeSource{}, cfg)
	require.NoError(t, err)

	body, err = json.Marshal(report)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "installUid")
}

//nolint:paralleltest // mutates version.Version
func TestSend(t *testing.T) {
	setVersion(t, "1.2.3")

	var got map[string]any

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "dbbat/1.2.3", r.Header.Get("User-Agent"))

		body, _ := io.ReadAll(r.Body)
		assert.NoError(t, json.Unmarshal(body, &got))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	err := Send(context.Background(), receiver.Client(), receiver.URL, Report{SchemaVersion: 1, InstallUID: "u"})
	require.NoError(t, err)
	assert.Equal(t, "u", got["installUid"])
	assert.Equal(t, "ok", OutcomeStatus(err))

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "secret body that must not be stored", http.StatusInternalServerError)
	}))
	defer failing.Close()

	err = Send(context.Background(), failing.Client(), failing.URL, Report{})
	require.Error(t, err)
	assert.Equal(t, "error: HTTP 500", OutcomeStatus(err))

	failing.Close()

	err = Send(context.Background(), http.DefaultClient, failing.URL, Report{})
	require.Error(t, err)
	assert.Equal(t, "error: network", OutcomeStatus(err))

	assert.Equal(t, "error: timeout", OutcomeStatus(context.DeadlineExceeded))
	assert.Equal(t, "error: request", OutcomeStatus(errBoom))
}
