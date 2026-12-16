package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/store"
)

// parseStrictUUIDQuery reads a UUID query parameter, answering 400 rather than
// dropping the filter when it does not parse.
//
// The pre-existing parameters (user_id, database_id, before) keep their
// silent-ignore behavior for compatibility — see the spec of record — but a
// filter that vanishes on a typo fails *open*: it returns more rows than were
// asked for, and nothing on the page says so. Every parameter added from here
// on refuses instead.
//
// Returns false, having already written the error response, when the request
// must not proceed. An absent parameter is not an error; out stays nil.
func parseStrictUUIDQuery(c *gin.Context, name string, out **uuid.UUID) bool {
	raw := c.Query(name)
	if raw == "" {
		return true
	}

	uid, err := uuid.Parse(raw)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid "+name+": must be a UUID")

		return false
	}

	*out = &uid

	return true
}

// parseStrictBoolQuery is parseStrictUUIDQuery's boolean half, and follows the
// same rule: a value that is not exactly `true` or `false` is a 400, never a
// filter that quietly disappears.
//
// Exactly those two spellings — not strconv.ParseBool's `1`/`t`/`TRUE`/`yes`
// family. The parameter is written by the UI and read by humans reading a
// shared URL; accepting six spellings of true buys nothing and makes the
// boundary between "accepted" and "refused" impossible to state.
//
// An absent parameter leaves *out untouched, so the zero value means
// unfiltered.
func parseStrictBoolQuery(c *gin.Context, name string, out *bool) bool {
	switch c.Query(name) {
	case "":
		return true
	case "true":
		*out = true

		return true
	case "false":
		*out = false

		return true
	default:
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			"invalid "+name+": must be true or false")

		return false
	}
}

// parseGrantProvenanceQuery reads the multi-valued grant_provenance parameter
// (`approved`, or `approved,direct`), rejecting an unknown value.
//
// Multi-valued rather than a `manually_approved=true` boolean because a
// boolean has nowhere to put `direct`: an admin-issued grant is unquestionably
// manual and just as unquestionably was never approved, so either answer makes
// the flag mean something other than what half its readers expect.
func parseGrantProvenanceQuery(c *gin.Context, out *[]store.GrantProvenance) bool {
	raw := c.Query("grant_provenance")
	if raw == "" {
		return true
	}

	values := make([]store.GrantProvenance, 0, 3)

	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		value, ok := store.ParseGrantProvenance(part)
		if !ok {
			writeError(c, http.StatusBadRequest, ErrCodeValidationError,
				"invalid grant_provenance: must be one of approved, auto, direct")

			return false
		}

		values = append(values, value)
	}

	*out = values

	return true
}

// parseSessionFilters reads the session-scoped observability filters shared by
// GET /connections and GET /queries, so both endpoints accept exactly the same
// parameters with exactly the same validation.
//
// server_group_uid is resolved to its members **live, at query time** (see
// store.observabilityFilters): a filtered view is a view of the group's
// *current* membership, not of membership at session time — the same rule
// grant scope follows everywhere else — and a group holding no servers returns
// zero rows rather than silently going unfiltered.
//
// Returns false, having already answered the request, when a parameter is
// malformed.
func parseSessionFilters(
	c *gin.Context,
	serverGroupUID, grantUID, grantDefinitionUID **uuid.UUID,
	provenance *[]store.GrantProvenance,
) bool {
	return parseStrictUUIDQuery(c, "server_group_uid", serverGroupUID) &&
		parseStrictUUIDQuery(c, "grant_uid", grantUID) &&
		parseStrictUUIDQuery(c, "grant_definition_uid", grantDefinitionUID) &&
		parseGrantProvenanceQuery(c, provenance)
}

// uidSuffixPattern matches the "c=" tag shared.BuildUpstreamName stamps on
// the upstream application/program name: the last 12 hex characters of a
// connection uuid. Case-insensitive on input (a DBA may paste it from a
// tool that upper-cases hex); normalized to lowercase before it reaches the
// store, matching the lowercase text form right(uid::text, 12) produces.
var uidSuffixPattern = regexp.MustCompile(`^[0-9a-fA-F]{12}$`)

// parseUIDSuffixQuery reads the uid_suffix filter, answering 400 rather than
// silently dropping it on a malformed value — the same "fail closed" rule
// parseStrictUUIDQuery documents for every filter added since.
func parseUIDSuffixQuery(c *gin.Context, out *string) bool {
	raw := c.Query("uid_suffix")
	if raw == "" {
		return true
	}

	if !uidSuffixPattern.MatchString(raw) {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			"invalid uid_suffix: must be 12 hex characters")

		return false
	}

	*out = strings.ToLower(raw)

	return true
}

// parseLimitOffset reads `limit` (default 100) and `offset`; unparseable
// values are ignored, as everywhere else in the listings.
func parseLimitOffset(c *gin.Context) (int, int) {
	limit, offset := 100, 0

	if raw := c.Query("limit"); raw != "" {
		limit = 0
		if val, err := strconv.Atoi(raw); err == nil {
			limit = val
		}
	}

	if val, err := strconv.Atoi(c.Query("offset")); err == nil {
		offset = val
	}

	return limit, offset
}

// parseListSort reads and validates `sort` and `order`, and refuses `before`
// (a uid keyset) combined with a non-default sort. It writes the 400 itself.
func parseListSort(c *gin.Context, validKey func(string) bool, isDefault func(string) bool, sort, order *string) bool {
	*sort = c.Query("sort")
	*order = c.Query("order")

	if _, ok := c.GetQuery("sort"); ok && !validKey(*sort) {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid sort key")
		return false
	}

	if _, ok := c.GetQuery("order"); ok && !store.ValidSortOrder(*order) {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "order must be asc or desc")
		return false
	}

	if !isDefault(*sort) && c.Query("before") != "" {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			"before cannot be combined with a non-default sort; page with offset")
		return false
	}

	return true
}

// handleListConnections lists connections based on user role
func (s *Server) handleListConnections(c *gin.Context) {
	currentUser := getCurrentUser(c)
	filter := store.ConnectionFilter{}

	// Parse query parameters
	if userID := c.Query("user_id"); userID != "" {
		if uid, err := uuid.Parse(userID); err == nil {
			filter.UserID = &uid
		}
	}

	if databaseID := c.Query("database_id"); databaseID != "" {
		if uid, err := uuid.Parse(databaseID); err == nil {
			filter.DatabaseID = &uid
		}
	}

	if !parseSessionFilters(c, &filter.ServerGroupUID, &filter.GrantUID,
		&filter.GrantDefinitionUID, &filter.GrantProvenance) {
		return
	}

	// Still-open sessions. Applied in the database like every other filter:
	// the UI used to narrow the fetched page instead, which answered "no live
	// sessions" whenever the live ones were not among the newest rows.
	if !parseStrictBoolQuery(c, "active", &filter.ActiveOnly) {
		return
	}

	if !parseListSort(c, store.ValidConnectionSort, store.IsDefaultConnectionSort, &filter.Sort, &filter.Order) {
		return
	}

	if before := c.Query("before"); before != "" {
		if uid, err := uuid.Parse(before); err == nil {
			filter.BeforeUID = &uid
		}
	}

	if !parseUIDSuffixQuery(c, &filter.UIDSuffix) {
		return
	}

	if limit := c.Query("limit"); limit != "" {
		if val, err := strconv.Atoi(limit); err == nil {
			filter.Limit = val
		}
	} else {
		filter.Limit = 100 // Default limit
	}

	if offset := c.Query("offset"); offset != "" {
		if val, err := strconv.Atoi(offset); err == nil {
			filter.Offset = val
		}
	}

	// Connector can only see their own connections.
	//
	// This overwrite is deliberately the *last* thing that touches the filter:
	// every parameter above has already been parsed, so a connector who sends a
	// crafted user_id cannot widen their scope — whatever they asked for is
	// replaced by their own UID here. Do not move it above the parsing.
	if !currentUser.IsAdmin() && !currentUser.IsViewer() {
		filter.UserID = &currentUser.UID
	}

	connections, err := s.store.ListConnections(c.Request.Context(), filter)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list connections")
		return
	}

	successResponse(c, gin.H{"connections": connections})
}

// handleGetConnection retrieves a single connection based on user role.
// Connectors may only fetch their own connections; a connection belonging to
// another user is reported as 404 (not 403) so its existence isn't leaked,
// matching handleListConnections' filtering behavior.
func (s *Server) handleGetConnection(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid connection UID")
		return
	}

	currentUser := getCurrentUser(c)

	conn, err := s.store.GetConnectionByUID(c.Request.Context(), uid)
	if err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "connection not found")
		return
	}

	// Connector can only see their own connections. Report 404, not 403, so
	// connectors can't learn that a connection they don't own exists.
	if !currentUser.IsAdmin() && !currentUser.IsViewer() && conn.UserID != currentUser.UID {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "connection not found")
		return
	}

	successResponse(c, connectionDetailResponse{
		Connection:         conn,
		Dump:               s.dumpMetadata(c, uid),
		Grant:              s.grantSummary(c, conn),
		RowsLocation:       rowsLocation(conn),
		StatementsRetained: !s.store.StatementsPastRetention(c.Request.Context(), *conn),
		TerminatedBy:       s.terminationRequester(c, conn),
	})
}

// terminationRequester resolves the admin who asked for this session to end, so
// the page can say "terminated by alice" rather than showing a bare uuid or
// nothing at all.
//
// nil when nobody asked. A requester whose account has since been deleted
// resolves to nil too (the column is ON DELETE SET NULL), and a lookup failure
// is downgraded the same way grantSummary downgrades its own: the page can live
// without the name, and a detail that cannot be resolved must not fail the
// whole request.
func (s *Server) terminationRequester(c *gin.Context, conn *store.Connection) *TerminationRequester {
	if conn.TerminateRequestedBy == nil {
		return nil
	}

	user, err := s.store.GetUserByUID(c.Request.Context(), *conn.TerminateRequestedBy)
	if err != nil {
		s.logger.WarnContext(c.Request.Context(), "connection references a terminating user that could not be resolved",
			slog.Any("connection_uid", conn.UID),
			slog.Any("user_uid", *conn.TerminateRequestedBy),
			slog.Any("error", err))

		return nil
	}

	return &TerminationRequester{UID: user.UID, Username: user.Username}
}

// TerminationRequester names the admin behind connections.terminate_requested_by.
type TerminationRequester struct {
	UID      uuid.UUID `json:"uid"`
	Username string    `json:"username"`
}

// connectionDetailResponse decorates a connection with capture metadata and a
// grant summary, for GET /connections/{uid} only. The list endpoint
// (handleListConnections) keeps returning bare store.Connection rows:
// statting a capture — local or remote — or resolving the linked grant for
// every row of a paginated list is a needless fan-out that a single detail
// fetch doesn't pay.
type connectionDetailResponse struct {
	*store.Connection

	Dump  DumpMetadata  `json:"dump"`
	Grant *GrantSummary `json:"grant"`

	// RowsLocation says where this session's captured result rows are: "store"
	// (PostgreSQL), "archive" (the archive bucket) or "deleted" (the archive
	// object was deleted at its delete window).
	RowsLocation string `json:"rows_location"`

	// StatementsRetained is false when DBB_RETENTION_QUERIES_DELETE_AFTER can account
	// for this session having fewer statements in the store than it ran — i.e.
	// the session started before the statement cutoff.
	//
	// It exists because DBB_RETENTION_CONNECTIONS_DELETE_AFTER can outlive
	// DBB_RETENTION_QUERIES_DELETE_AFTER, which makes "a closed session whose
	// statement feed is empty" the *normal* state of every session between the
	// two windows. Without this the UI cannot tell that from a session that
	// genuinely ran nothing, and the `queries` counter on the row is a lifetime
	// counter, so it does not settle it either.
	//
	// A derived boolean on the resource the page already fetches, rather than a
	// new endpoint for one flag or the two raw windows on a config payload: the
	// question the UI asks is about *this* session, and the rule that answers
	// it (Store.StatementsPastRetention) is the same one chain verification
	// uses, so it stays in one place.
	StatementsRetained bool `json:"statements_retained"`

	// TerminatedBy is the admin who asked for this session to end, resolved
	// from terminate_requested_by. nil when nobody did — which is every
	// session that ended on its own, and every session dbbat's own watchdogs
	// ended.
	TerminatedBy *TerminationRequester `json:"terminated_by,omitempty"`
}

// GrantSummary is the slice of an access grant a connection detail page needs
// to answer "under which grant did this session run?" without a second
// round trip: controls, validity window, revocation state and priority.
//
// Controls are read from the grant's definition — grants carry no shape of
// their own — so the summary also names that definition, which is what the
// page links to for the full policy.
type GrantSummary struct {
	UID                     uuid.UUID `json:"uid"`
	Controls                []string  `json:"controls"`
	StartsAt                time.Time `json:"starts_at"`
	ExpiresAt               time.Time `json:"expires_at"`
	Revoked                 bool      `json:"revoked"`
	Priority                int16     `json:"priority"`
	GrantDefinitionID       uuid.UUID `json:"grant_definition_id"`
	GrantDefinitionName     string    `json:"grant_definition_name"`
	GrantDefinitionSlug     string    `json:"grant_definition_slug"`
	GrantDefinitionIsActive bool      `json:"grant_definition_is_active"`
}

// grantSummary resolves the grant a connection was stamped with, if any.
// A nil GrantUID (a connection predating the stamp) and a lookup failure (the
// stamped grant has since been deleted — grants are normally only revoked,
// never deleted, but the FK does not forbid it) are both reported the same
// way: no grant summary, rather than failing the whole request over a detail
// the UI can live without.
func (s *Server) grantSummary(c *gin.Context, conn *store.Connection) *GrantSummary {
	if conn.GrantUID == nil {
		return nil
	}

	grant, err := s.store.GetGrantByUID(c.Request.Context(), *conn.GrantUID)
	if err != nil {
		s.logger.WarnContext(c.Request.Context(), "connection references a grant that could not be resolved",
			slog.Any("connection_uid", conn.UID), slog.Any("grant_uid", *conn.GrantUID), slog.Any("error", err))

		return nil
	}

	summary := &GrantSummary{
		UID:               grant.UID,
		Controls:          grant.Controls(),
		StartsAt:          grant.StartsAt,
		ExpiresAt:         grant.ExpiresAt,
		Revoked:           grant.RevokedAt != nil,
		Priority:          grant.Priority,
		GrantDefinitionID: grant.GrantDefinitionID,
	}

	if def := grant.Definition; def != nil {
		summary.GrantDefinitionName = def.Name
		summary.GrantDefinitionSlug = def.Slug
		summary.GrantDefinitionIsActive = def.IsActive
	}

	return summary
}

// DumpMetadata reports whether a session capture is available for download
// and, if so, how large it is — enough for the UI to label the download
// action and warn before pulling a multi-megabyte file.
type DumpMetadata struct {
	Available bool  `json:"available"`
	SizeBytes int64 `json:"size_bytes"`
}

// validApprovalStatuses are the states an approval hold can be listed by.
var validApprovalStatuses = []string{
	store.ApprovalPending,
	store.ApprovalApproved,
	store.ApprovalDenied,
	store.ApprovalAbandoned,
}

// parseApprovalStatusQuery reads the approval_status filter.
//
// A per-*statement* property, and a different axis from grant_provenance: this
// one says which individual statements a second human released, that one says
// which access the whole session ran under. They are never folded together.
func parseApprovalStatusQuery(c *gin.Context, out **string) bool {
	raw := c.Query("approval_status")
	if raw == "" {
		return true
	}

	for _, valid := range validApprovalStatuses {
		if raw == valid {
			value := raw
			*out = &value

			return true
		}
	}

	writeError(c, http.StatusBadRequest, ErrCodeValidationError,
		"invalid approval_status: must be one of "+strings.Join(validApprovalStatuses, ", "))

	return false
}

// validDynamicSQLMarkers are the values the dynamic_sql filter accepts — the
// values the queries.dynamic_sql CHECK constraint admits.
var validDynamicSQLMarkers = []string{store.DynamicSQLOpaque}

// parseDynamicSQLQuery reads the dynamic_sql filter, the same way as
// approval_status: empty is no filter, anything outside the known values a 400
// rather than a silently empty page.
//
// Also a per-statement property. Rows written before the marker existed carry
// none, so this lists what was flagged, never everything that ran dynamic SQL.
func parseDynamicSQLQuery(c *gin.Context, out **string) bool {
	raw := c.Query("dynamic_sql")
	if raw == "" {
		return true
	}

	for _, valid := range validDynamicSQLMarkers {
		if raw == valid {
			value := raw
			*out = &value

			return true
		}
	}

	writeError(c, http.StatusBadRequest, ErrCodeValidationError,
		"invalid dynamic_sql: must be one of "+strings.Join(validDynamicSQLMarkers, ", "))

	return false
}

// maxQueryTextFilterLen caps the q search text of GET /queries, in characters.
const maxQueryTextFilterLen = 500

// parseQueryTextFilter reads the q search text of GET /queries: trimmed, empty
// meaning no filter, 400 above maxQueryTextFilterLen characters.
func parseQueryTextFilter(c *gin.Context, out *string) bool {
	text := strings.TrimSpace(c.Query("q"))
	if utf8.RuneCountInString(text) > maxQueryTextFilterLen {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("invalid q: must be at most %d characters", maxQueryTextFilterLen))

		return false
	}

	*out = text

	return true
}

// handleListQueries lists queries with optional filters.
//
// Every session-scoped filter means here exactly what it means on
// GET /connections, and is applied by the same store code — including
// server_group_uid's live membership resolution and the rule that an empty
// group returns zero rows.
//
// There is no per-caller scoping overwrite as there is on the connections
// listing: this route is behind requireAdminOrViewer, so a connector never
// reaches the handler at all and cannot widen anything with a crafted
// user_id — they are answered 403 before parsing begins.
func (s *Server) handleListQueries(c *gin.Context) {
	filter := store.QueryFilter{}

	// Parse query parameters
	if connectionID := c.Query("connection_id"); connectionID != "" {
		if uid, err := uuid.Parse(connectionID); err == nil {
			filter.ConnectionID = &uid
		}
	}

	if userID := c.Query("user_id"); userID != "" {
		if uid, err := uuid.Parse(userID); err == nil {
			filter.UserID = &uid
		}
	}

	if databaseID := c.Query("database_id"); databaseID != "" {
		if uid, err := uuid.Parse(databaseID); err == nil {
			filter.DatabaseID = &uid
		}
	}

	if !parseSessionFilters(c, &filter.ServerGroupUID, &filter.GrantUID,
		&filter.GrantDefinitionUID, &filter.GrantProvenance) {
		return
	}

	if !parseApprovalStatusQuery(c, &filter.ApprovalStatus) {
		return
	}

	if !parseDynamicSQLQuery(c, &filter.DynamicSQL) {
		return
	}

	if !parseQueryTextFilter(c, &filter.Text) {
		return
	}

	if startTime := c.Query("start_time"); startTime != "" {
		if t, err := time.Parse(time.RFC3339, startTime); err == nil {
			filter.StartTime = &t
		}
	}

	if endTime := c.Query("end_time"); endTime != "" {
		if t, err := time.Parse(time.RFC3339, endTime); err == nil {
			filter.EndTime = &t
		}
	}

	if !parseListSort(c, store.ValidQuerySort, store.IsDefaultQuerySort, &filter.Sort, &filter.Order) {
		return
	}

	if before := c.Query("before"); before != "" {
		if uid, err := uuid.Parse(before); err == nil {
			filter.BeforeUID = &uid
		}
	}

	filter.Limit, filter.Offset = parseLimitOffset(c)

	queries, err := s.store.ListQueries(c.Request.Context(), filter)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list queries")
		return
	}

	successResponse(c, gin.H{"queries": queries})
}

// handleGetQuery retrieves a query without its result rows
func (s *Server) handleGetQuery(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid query UID")
		return
	}

	query, err := s.store.GetQuery(c.Request.Context(), uid)
	if err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "query not found")
		return
	}

	successResponse(c, query)
}

// handleListAudit lists audit events with optional filters
func (s *Server) handleListAudit(c *gin.Context) {
	filter := store.AuditFilter{}

	// Parse query parameters
	if eventType := c.Query("event_type"); eventType != "" {
		filter.EventType = &eventType
	}

	if userID := c.Query("user_id"); userID != "" {
		if uid, err := uuid.Parse(userID); err == nil {
			filter.UserID = &uid
		}
	}

	if performedBy := c.Query("performed_by"); performedBy != "" {
		if uid, err := uuid.Parse(performedBy); err == nil {
			filter.PerformedBy = &uid
		}
	}

	if startTime := c.Query("start_time"); startTime != "" {
		if t, err := time.Parse(time.RFC3339, startTime); err == nil {
			filter.StartTime = &t
		}
	}

	if endTime := c.Query("end_time"); endTime != "" {
		if t, err := time.Parse(time.RFC3339, endTime); err == nil {
			filter.EndTime = &t
		}
	}

	if before := c.Query("before"); before != "" {
		if uid, err := uuid.Parse(before); err == nil {
			filter.BeforeUID = &uid
		}
	}

	if limit := c.Query("limit"); limit != "" {
		if val, err := strconv.Atoi(limit); err == nil {
			filter.Limit = val
		}
	} else {
		filter.Limit = 100 // Default limit
	}

	if offset := c.Query("offset"); offset != "" {
		if val, err := strconv.Atoi(offset); err == nil {
			filter.Offset = val
		}
	}

	events, err := s.store.ListAuditEvents(c.Request.Context(), filter)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list audit events")
		return
	}

	redactAuditPasswords(events)

	successResponse(c, gin.H{"audit_events": events})
}

// handleGetQueryRows retrieves paginated rows for a specific query
func (s *Server) handleGetQueryRows(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid query UID")
		return
	}

	// Parse cursor parameter
	cursor := c.Query("cursor")

	// Parse limit parameter
	limit := store.DefaultQueryRowsLimit
	if limitStr := c.Query("limit"); limitStr != "" {
		val, err := strconv.Atoi(limitStr)
		if err != nil || val < 1 {
			writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid limit")
			return
		}
		if val > store.MaxQueryRowsLimit {
			writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid limit")
			return
		}
		limit = val
	}

	if _, handled := s.archivedQueryRows(c, uid, cursor, limit); handled {
		return
	}

	result, err := s.store.GetQueryRows(c.Request.Context(), uid, cursor, limit)
	if err != nil {
		if errors.Is(err, store.ErrQueryNotFound) {
			writeError(c, http.StatusNotFound, ErrCodeNotFound, "query not found")
			return
		}
		if errors.Is(err, store.ErrInvalidCursor) {
			writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid cursor")
			return
		}
		writeInternalError(c, s.logger, err, "failed to get query rows")
		return
	}

	successResponse(c, result)
}

const (
	dumpFileExt         = dump.FileExt
	dumpFileContentType = dump.ContentType
)

// dumpsEnabled reports whether this process captures sessions at all. The
// spool directory is the switch even when uploads are configured: captures are
// always written locally first.
func (s *Server) dumpsEnabled() bool {
	return s.config != nil && s.config.Dump.Dir != ""
}

// localDumpPath is where a capture sits while it is still in the spool.
func (s *Server) localDumpPath(uid uuid.UUID) string {
	return filepath.Join(s.config.Dump.Dir, uid.String()+dumpFileExt)
}

// remoteDumpKey returns the blob key of an uploaded capture, or "" when there
// is none. A missing connection row is reported as no capture: the caller is
// asking for a capture, not for the row.
func (s *Server) remoteDumpKey(c *gin.Context, uid uuid.UUID) string {
	if s.dumpStorage == nil {
		return ""
	}

	conn, err := s.store.GetConnectionByUID(c.Request.Context(), uid)
	if err != nil {
		return ""
	}

	return conn.DumpKey
}

// dumpLocator resolves what is known about a connection's capture — a stat
// of the local spool file and a lookup of the remote key — in one place, so
// the three call sites that care (the detail metadata, the download and the
// delete handlers) agree on how a capture is found instead of each re-joining
// the path and re-statting by hand.
//
// It does not itself decide "local wins" or "delete both": that policy stays
// with each caller, since download and delete want different answers to
// "what do I do when both are present" (serve the nearer one vs. remove
// every copy).
type dumpLocator struct {
	localPath string
	localInfo os.FileInfo // nil when no local spool file
	remoteKey string      // "" when no object is recorded (or no storage configured)
}

// resolveDump locates uid's capture: stats the local spool file and looks up
// the remote key recorded on the connection row, if any. Callers must check
// s.dumpsEnabled() themselves first — this always looks, so its zero value
// isn't a reliable "dumps are disabled" signal.
func (s *Server) resolveDump(c *gin.Context, uid uuid.UUID) dumpLocator {
	loc := dumpLocator{localPath: s.localDumpPath(uid)}

	if info, err := os.Stat(loc.localPath); err == nil {
		loc.localInfo = info
	}

	loc.remoteKey = s.remoteDumpKey(c, uid)

	return loc
}

// available reports whether a capture exists anywhere, local or remote.
func (l dumpLocator) available() bool {
	return l.localInfo != nil || l.remoteKey != ""
}

// dumpMetadata reports whether uid has a downloadable capture and its size,
// for the connection detail response. A remote-only capture costs one extra
// Stat round trip to the bucket; that is acceptable for a single detail
// fetch even though it would not be for a paginated list.
func (s *Server) dumpMetadata(c *gin.Context, uid uuid.UUID) DumpMetadata {
	if !s.dumpsEnabled() {
		return DumpMetadata{}
	}

	loc := s.resolveDump(c, uid)

	if loc.localInfo != nil {
		return DumpMetadata{Available: true, SizeBytes: loc.localInfo.Size()}
	}

	if loc.remoteKey != "" {
		if size, err := s.dumpStorage.Stat(c.Request.Context(), loc.remoteKey); err == nil {
			return DumpMetadata{Available: true, SizeBytes: size}
		}
	}

	return DumpMetadata{}
}

// handleGetConnectionDump downloads the raw pcapng session capture for a
// connection.
//
// Local spool first, uploaded object second. That order matches the lifecycle:
// a capture lives in the spool until it is uploaded, and the key is only
// recorded once the object is in place, so at most one of the two is ever
// authoritative — and the local copy avoids a network round trip for the
// sessions this replica served itself.
func (s *Server) handleGetConnectionDump(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid connection UID")
		return
	}

	if !s.dumpsEnabled() {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "dumps are not enabled")
		return
	}

	loc := s.resolveDump(c, uid)

	if loc.localInfo != nil {
		c.Header("Content-Type", dumpFileContentType)
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, uid, dumpFileExt))
		c.File(loc.localPath)

		return
	}

	if loc.remoteKey == "" {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "no dump available for this connection")
		return
	}

	body, err := s.dumpStorage.Open(c.Request.Context(), loc.remoteKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(c, http.StatusNotFound, ErrCodeNotFound, "no dump available for this connection")
			return
		}

		writeInternalError(c, s.logger, err, "failed to read dump")

		return
	}

	defer func() { _ = body.Close() }()

	c.Header("Content-Type", dumpFileContentType)
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, uid, dumpFileExt))
	c.Status(http.StatusOK)

	if _, err := io.Copy(c.Writer, body); err != nil {
		// Headers are already on the wire; all that is left is to say so.
		s.logger.ErrorContext(c.Request.Context(), "failed to stream dump",
			slog.String("connection_uid", uid.String()), slog.Any("error", err))
	}
}

// handleDeleteConnectionDump deletes the capture of a connection, wherever it
// currently lives — the local spool, blob storage, or both while an upload is
// in flight.
func (s *Server) handleDeleteConnectionDump(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid connection UID")
		return
	}

	if !s.dumpsEnabled() {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "dumps are not enabled")
		return
	}

	loc := s.resolveDump(c, uid)
	if !loc.available() {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "no dump available for this connection")
		return
	}

	var (
		locations []string
		sizeBytes int64
		sizeKnown bool
	)

	if loc.localInfo != nil {
		if err := os.Remove(loc.localPath); err != nil && !os.IsNotExist(err) {
			writeInternalError(c, s.logger, err, "failed to delete dump")
			return
		}

		locations = append(locations, "local")
		sizeBytes, sizeKnown = loc.localInfo.Size(), true
	}

	// An upload may have been in flight when the capture was resolved: the
	// spool file was there and no key yet. Re-reading the key after removing
	// the file closes that window from this side — a key recorded before the
	// removal is seen here, and an upload that records its key after the
	// removal sees the spool file gone and undoes itself (dump.Uploader).
	uploadMayBeInFlight := false

	if loc.localInfo != nil && s.dumpStorage != nil {
		if key := s.remoteDumpKey(c, uid); key != "" {
			loc.remoteKey = key
		}

		uploadMayBeInFlight = loc.remoteKey == ""
	}

	if loc.remoteKey != "" {
		if size, err := s.dumpStorage.Stat(c.Request.Context(), loc.remoteKey); err == nil && !sizeKnown {
			sizeBytes, sizeKnown = size, true
		}

		if err := s.dumpStorage.Delete(c.Request.Context(), loc.remoteKey); err != nil {
			writeInternalError(c, s.logger, err, "failed to delete dump")
			return
		}

		if err := s.store.ClearConnectionDumpKey(c.Request.Context(), uid); err != nil {
			writeInternalError(c, s.logger, err, "failed to delete dump")
			return
		}

		locations = append(locations, "remote")
	}

	s.auditDumpDeleted(c, dumpDeletion{
		uid:                 uid,
		locations:           locations,
		key:                 loc.remoteKey,
		size:                sizeBytes,
		sizeKnown:           sizeKnown,
		uploadMayBeInFlight: uploadMayBeInFlight,
	})

	c.Status(http.StatusNoContent)
}

// dumpDeletion is what one capture delete did, for its audit entry.
type dumpDeletion struct {
	uid                 uuid.UUID
	locations           []string
	key                 string
	size                int64
	sizeKnown           bool
	uploadMayBeInFlight bool
}

// auditDumpDeleted writes the chained dump.deleted entry. A failure to write it
// is logged, not returned: the capture is already gone.
func (s *Server) auditDumpDeleted(c *gin.Context, d dumpDeletion) {
	details := map[string]any{
		"connection_uid": d.uid,
		"source":         "api",
		"locations":      d.locations,
	}

	if d.key != "" {
		details["key"] = d.key
	}

	if d.sizeKnown {
		details["size_bytes"] = d.size
	}

	if d.uploadMayBeInFlight {
		// Only the local copy was removed and blob storage is configured: an
		// upload of it may have been running. It undoes itself when it sees
		// the spool file gone; this flag explains any object seen before that.
		details["upload_may_be_in_flight"] = true
	}

	raw, err := json.Marshal(details)
	if err != nil {
		s.logger.ErrorContext(c.Request.Context(), "failed to encode the dump deletion audit entry",
			slog.Any("error", err))

		return
	}

	event := &store.AuditEvent{EventType: store.AuditEventDumpDeleted, Details: raw}
	if user := getCurrentUser(c); user != nil {
		event.PerformedBy = &user.UID
	}

	if err := s.store.LogAuditEvent(c.Request.Context(), event); err != nil {
		s.logger.ErrorContext(c.Request.Context(), "failed to record the dump deletion",
			slog.Any("error", err))
	}
}
