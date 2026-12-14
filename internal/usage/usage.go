// Package usage builds and sends the anonymous daily usage ping.
//
// DBBat is self-hosted, so without a signal nobody knows how many installs
// exist, which versions they run, which database protocols they proxy or which
// features they turn on. Once a day, one install-wide JSON document goes to
// https://usage.dbbat.com/v1/dbbat/pings (github.com/fclairamb/install-pings).
//
// The payload carries counts, versions and host facts. It never carries
// anything a user or an operator typed: no name, host, port, username, label,
// statement, email or URL. Report is the only producer of the payload, used by
// the sender and by the admin endpoint that shows it, so what an operator reads
// is what leaves.
//
// Off with DBB_I_USE_BUT_DONT_WANT_TO_HELP=true, in the test and demo run
// modes, and in development builds.
package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/version"
)

// SchemaVersion is bumped only when a field changes meaning, never when one is
// added.
const SchemaVersion = 1

const (
	// FirstDelay is how long after the identity is created the first ping goes:
	// an install tried and thrown away within the day never sends anything.
	FirstDelay = 12 * time.Hour
	// Interval is the time between two pings.
	Interval = 24 * time.Hour
	// sendTimeout bounds one POST.
	sendTimeout = 10 * time.Second
)

// Reasons the ping is off.
const (
	DisabledOptOut   = "opt_out"
	DisabledRunMode  = "run_mode"
	DisabledDevBuild = "dev_build"
	DisabledNoURL    = "no_url"
)

// devVersion is version.Version when the binary was not built by the release
// pipeline.
const devVersion = "dev"

// otherKind is where a kind outside the built-in lists is summed, so a value
// that came from somewhere unexpected never leaves under its own name.
const otherKind = "other"

// The built-in kinds, and the only ones reported by name.
var (
	knownRoles        = []string{store.RoleAdmin, store.RoleViewer, store.RoleConnector}
	knownProtocols    = []string{store.ProtocolPostgreSQL, store.ProtocolOracle, store.ProtocolMySQL, store.ProtocolMariaDB, store.ProtocolMongoDB, store.ProtocolMSSQL}
	knownTunnels      = []string{store.ProtocolSSH, store.ProtocolKubernetes}
	knownControls     = []string{store.ControlReadOnly, store.ControlBlockCopy, store.ControlBlockDDL, store.ControlBlockOpaqueDynamicSQL}
	knownIdentityKind = []string{store.IdentityTypeSlack, "oidc"}
)

// Enabled reports whether this process may send the ping, and why not.
func Enabled(cfg *config.Config) (bool, string) {
	switch {
	case cfg.Usage.OptOut:
		return false, DisabledOptOut
	case cfg.RunMode == config.RunModeTest || cfg.RunMode == config.RunModeDemo:
		return false, DisabledRunMode
	case version.Version == devVersion:
		return false, DisabledDevBuild
	case cfg.Usage.URL == "":
		return false, DisabledNoURL
	}

	return true, ""
}

// Report is the payload. The receiver only checks the envelope
// (schemaVersion, installUid, date); the rest is DBBat's own.
type Report struct {
	SchemaVersion int       `json:"schemaVersion"`
	InstallUID    string    `json:"installUid,omitempty"`
	Date          time.Time `json:"date"`
	Version       string    `json:"version"`
	Context       Context   `json:"context"`
	Metrics       Metrics   `json:"metrics"`
}

// Context describes the install: where and how it runs. Facts, not usage.
type Context struct {
	Commit           string     `json:"commit,omitempty"`
	FirstVersion     string     `json:"firstVersion,omitempty"`
	FirstInstalledAt *time.Time `json:"firstInstalledAt,omitempty"`
	OS               string     `json:"os"`
	Arch             string     `json:"arch"`
	CPUs             int        `json:"cpus"`
	Runtime          string     `json:"runtime"`
	// StoragePostgresMajor is the major version of the PostgreSQL DBBat keeps
	// its own data in (not of any proxied target).
	StoragePostgresMajor int64 `json:"storagePostgresMajor,omitempty"`
	// Instances is the number of DBBat processes sharing the store.
	Instances int64 `json:"instances"`
}

// Metrics says what the install uses: counts per built-in kind, and switches.
type Metrics struct {
	Users       int64            `json:"users"`
	UsersByRole map[string]int64 `json:"usersByRole"`

	Servers           int64            `json:"servers"`
	ServersByProtocol map[string]int64 `json:"serversByProtocol"`
	ServersViaTunnel  int64            `json:"serversViaTunnel"`
	Tunnels           int64            `json:"tunnels"`
	TunnelsByType     map[string]int64 `json:"tunnelsByType"`

	UserGroups   int64 `json:"userGroups"`
	ServerGroups int64 `json:"serverGroups"`

	GrantDefinitions                     int64            `json:"grantDefinitions"`
	GrantDefinitionsByControl            map[string]int64 `json:"grantDefinitionsByControl"`
	GrantDefinitionsAutoApprove          int64            `json:"grantDefinitionsAutoApprove"`
	GrantDefinitionsWithQuota            int64            `json:"grantDefinitionsWithQuota"`
	GrantDefinitionsWithStatementTimeout int64            `json:"grantDefinitionsWithStatementTimeout"`
	ActiveGrants                         int64            `json:"activeGrants"`
	GrantRequests30d                     int64            `json:"grantRequests30d"`

	APIKeys              int64            `json:"apiKeys"`
	IdentitiesByProvider map[string]int64 `json:"identitiesByProvider"`

	Connections24h           int64            `json:"connections24h"`
	Connections24hByProtocol map[string]int64 `json:"connections24hByProtocol"`
	Queries24h               int64            `json:"queries24h"`

	// Listeners says which protocol listeners are on.
	Listeners map[string]bool `json:"listeners"`
	// Features says which optional features are on.
	Features Features `json:"features"`
}

// Features are the optional features an operator turns on, as booleans.
type Features struct {
	Approvals           bool `json:"approvals"`
	MCP                 bool `json:"mcp"`
	QueryTagging        bool `json:"queryTagging"`
	QueryTaggingOracle  bool `json:"queryTaggingOracle"`
	Dumps               bool `json:"dumps"`
	DumpUpload          bool `json:"dumpUpload"`
	Archive             bool `json:"archive"`
	QueryRetention      bool `json:"queryRetention"`
	ConnectionRetention bool `json:"connectionRetention"`
	StatementTimeout    bool `json:"statementTimeout"`
	SlackNotify         bool `json:"slackNotify"`
	SlackInteractive    bool `json:"slackInteractive"`
	SlackLogin          bool `json:"slackLogin"`
	OIDCLogin           bool `json:"oidcLogin"`
	OIDCRoleMapping     bool `json:"oidcRoleMapping"`
	EncryptionKeyFile   bool `json:"encryptionKeyFile"`
}

// Source is what Build reads. *store.Store satisfies it.
type Source interface {
	GetUsageCounts(ctx context.Context) (store.UsageCounts, error)
	GetUsageState(ctx context.Context) (store.UsageState, error)
	ResolveTaggingCached(ctx context.Context) store.Tagging
}

// Build produces the payload. It reads the identity but never creates it: an
// install whose ping is off gets a report without installUid, which is what
// the admin endpoint shows it would be refusing.
func Build(ctx context.Context, src Source, cfg *config.Config) (Report, error) {
	counts, err := src.GetUsageCounts(ctx)
	if err != nil {
		return Report{}, err
	}

	state, err := src.GetUsageState(ctx)
	if err != nil {
		return Report{}, err
	}

	tagging := src.ResolveTaggingCached(ctx)

	report := Report{
		SchemaVersion: SchemaVersion,
		Date:          time.Now().UTC().Truncate(time.Second),
		Version:       version.Version,
		Context: Context{
			OS:                   runtime.GOOS,
			Arch:                 runtime.GOARCH,
			CPUs:                 runtime.NumCPU(),
			Runtime:              detectRuntime(),
			StoragePostgresMajor: counts.StorageServerVersionNum / 10000,
			Instances:            counts.Instances,
		},
		Metrics: Metrics{
			Users:                                counts.Users,
			UsersByRole:                          keepKnown(counts.UsersByRole, knownRoles),
			Servers:                              counts.Servers,
			ServersByProtocol:                    keepKnown(counts.ServersByProtocol, knownProtocols),
			ServersViaTunnel:                     counts.ServersViaTunnel,
			Tunnels:                              counts.Tunnels,
			TunnelsByType:                        keepKnown(counts.TunnelsByType, knownTunnels),
			UserGroups:                           counts.UserGroups,
			ServerGroups:                         counts.ServerGroups,
			GrantDefinitions:                     counts.GrantDefinitions,
			GrantDefinitionsByControl:            keepKnown(counts.GrantDefinitionsByControl, knownControls),
			GrantDefinitionsAutoApprove:          counts.GrantDefinitionsAutoApprove,
			GrantDefinitionsWithQuota:            counts.GrantDefinitionsWithQuota,
			GrantDefinitionsWithStatementTimeout: counts.GrantDefinitionsWithStatementTimeout,
			ActiveGrants:                         counts.ActiveGrants,
			GrantRequests30d:                     counts.GrantRequests30d,
			APIKeys:                              counts.APIKeys,
			IdentitiesByProvider:                 keepKnown(counts.IdentitiesByProvider, knownIdentityKind),
			Connections24h:                       counts.Connections24h,
			Connections24hByProtocol:             keepKnown(counts.Connections24hByProtocol, knownProtocols),
			Queries24h:                           counts.Queries24h,
			Listeners: map[string]bool{
				store.ProtocolPostgreSQL: cfg.ListenPG != "",
				store.ProtocolOracle:     cfg.ListenOracle != "",
				store.ProtocolMySQL:      cfg.ListenMySQL != "",
				store.ProtocolMongoDB:    cfg.ListenMongo != "",
				store.ProtocolMSSQL:      cfg.ListenMSSQL != "",
			},
			Features: features(cfg, tagging),
		},
	}

	if version.Commit != "" && version.Commit != "unknown" {
		report.Context.Commit = version.Commit
	}

	if id := state.Identity; id != nil {
		report.InstallUID = id.InstallUID
		report.Context.FirstVersion = id.FirstVersion

		if !id.FirstInstalledAt.IsZero() {
			t := id.FirstInstalledAt
			report.Context.FirstInstalledAt = &t
		}
	}

	return report, nil
}

func features(cfg *config.Config, tagging store.Tagging) Features {
	windows := cfg.RetentionWindows()

	return Features{
		Approvals:           cfg.Approval.Enabled,
		MCP:                 cfg.MCP.Enabled,
		QueryTagging:        store.ResolveQueryTagging(tagging, cfg),
		QueryTaggingOracle:  store.ResolveOracleTaggingMode(tagging, cfg) != config.QueryTaggingOracleOff,
		Dumps:               cfg.Dump.Dir != "",
		DumpUpload:          cfg.Dump.UploadURL != "",
		Archive:             cfg.ArchiveURL != "",
		QueryRetention:      windows.Queries > 0,
		ConnectionRetention: windows.Connections > 0,
		StatementTimeout:    cfg.StatementTimeoutDuration() > 0,
		SlackNotify:         cfg.SlackNotify.BotToken != "",
		SlackInteractive:    cfg.SlackNotify.BotToken != "" && (cfg.SlackNotify.SigningSecret != "" || cfg.SlackNotify.AppToken != ""),
		SlackLogin:          cfg.SlackAuth.ClientID != "",
		OIDCLogin:           cfg.OIDCAuth.Issuer != "",
		OIDCRoleMapping:     cfg.OIDCAuth.Issuer != "" && cfg.OIDCAuth.RoleMapping != "",
		EncryptionKeyFile:   cfg.KeyFile != "",
	}
}

// keepKnown reports each built-in kind under its name, zero included so every
// install has the same keys, and sums everything else under "other".
func keepKnown(counts map[string]int64, known []string) map[string]int64 {
	out := make(map[string]int64, len(known)+1)
	for _, k := range known {
		out[k] = 0
	}

	for kind, n := range counts {
		if _, ok := out[kind]; ok && kind != otherKind {
			out[kind] += n

			continue
		}

		out[otherKind] += n
	}

	return out
}

// detectRuntime says where the process runs: kubernetes, docker, podman or
// binary.
func detectRuntime() string {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return "kubernetes"
	}

	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return "podman"
	}

	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "docker"
	}

	return "binary"
}

// Send posts the report. Any 2xx is a success. The response body is drained,
// never read into an error: the error says only what class of failure it was.
func Send(ctx context.Context, client *http.Client, url string, report Report) error {
	body, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "dbbat/"+version.Version)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &StatusError{Code: resp.StatusCode}
	}

	return nil
}

// StatusError is a non-2xx answer from the receiver.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.Code)
}

// OutcomeStatus turns a send result into the short text stored as
// last_status: "ok", or "error: " and a class, never a response body.
func OutcomeStatus(err error) string {
	if err == nil {
		return "ok"
	}

	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		return "error: " + statusErr.Error()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "error: timeout"
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "error: dns"
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "error: timeout"
		}

		return "error: network"
	}

	return "error: request"
}
