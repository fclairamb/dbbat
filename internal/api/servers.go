package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/store"
)

// CreateDatabaseRequest represents the request to create a database (or, when
// protocol is "ssh", an SSH bastion). Password is optional for SSH rows that
// authenticate with a private key.
type CreateDatabaseRequest struct {
	Name              string     `json:"name" binding:"required"`
	Description       string     `json:"description"`
	Host              string     `json:"host" binding:"required"`
	Port              int        `json:"port"`
	DatabaseName      string     `json:"database_name"`
	Username          string     `json:"username" binding:"required"`
	Password          string     `json:"password"`
	SSLMode           string     `json:"ssl_mode"`
	Protocol          string     `json:"protocol"`
	OracleServiceName string     `json:"oracle_service_name"`
	MongoAuthSource   string     `json:"mongo_auth_source"`
	Listable          *bool      `json:"listable"`
	ViaUID            *uuid.UUID `json:"via_uid"`
	// SSH bastion secrets (write-only, never returned).
	SSHPrivateKey string `json:"ssh_private_key"`
	SSHPassphrase string `json:"ssh_passphrase"`
	// Kubernetes cluster material. The ServiceAccount bearer token is sent as
	// Password — it is the row's secret, encrypted exactly like a database
	// password — while the CA bundle and the namespace are public and stored
	// in clear. There is deliberately no kubeconfig field: EKS/GKE kubeconfigs
	// authenticate through exec credential plugins, which a server daemon
	// cannot run.
	//
	// K8sCACert is optional: a row that supplies none gets a trust-on-first-use
	// pin instead, learned on the first connect and stored separately. Pasting
	// the bundle remains the stronger setup — see docs/kubernetes.md.
	K8sCACert                string `json:"k8s_ca_cert"`
	K8sNamespace             string `json:"k8s_namespace"`
	K8sInsecureSkipTLSVerify bool   `json:"k8s_insecure_skip_tls_verify"`
	// AccessApproverUserGroupUIDs / QueryApproverUserGroupUIDs name the user
	// groups allowed to decide grant *requests* for this server and to release
	// approval *holds* on statements against it. Omitted or empty falls back to
	// the server groups this server belongs to, and then to admins.
	AccessApproverUserGroupUIDs []uuid.UUID `json:"access_approver_user_group_uids"`
	QueryApproverUserGroupUIDs  []uuid.UUID `json:"query_approver_user_group_uids"`
	// TestConnection asks the API to validate the row by actually dialing it
	// once created. Opt-in, and never fatal: the outcome comes back as a
	// connection_test object alongside the created server.
	TestConnection bool `json:"test_connection"`
}

// UpdateDatabaseRequest represents the request to update a database
type UpdateDatabaseRequest struct {
	// ArchiveAfterSeconds and DeleteAfterSeconds are the server's retention
	// windows. Tri-state: absent leaves the value alone, null inherits, a number
	// sets it (0 means never).
	ArchiveAfterSeconds store.OptionalSeconds `json:"archive_after_seconds"`
	DeleteAfterSeconds  store.OptionalSeconds `json:"delete_after_seconds"`

	// Name renames the server, subject to the same slug rule creation enforces
	// (store.IsValidServerName). It is the one field clients actually type —
	// the PostgreSQL/MySQL/MongoDB database name, the Oracle SERVICE_NAME — so
	// a rename breaks every saved connection string using the old one, while
	// leaving already-authenticated sessions alone. Omitted (null) leaves it
	// unchanged; a name already taken by a live server is a 409, while the name of
	// a deleted server is free again.
	Name              *string    `json:"name"`
	Description       *string    `json:"description"`
	Host              *string    `json:"host"`
	Port              *int       `json:"port"`
	DatabaseName      *string    `json:"database_name"`
	Username          *string    `json:"username"`
	Password          *string    `json:"password"`
	SSLMode           *string    `json:"ssl_mode"`
	Protocol          *string    `json:"protocol"`
	OracleServiceName *string    `json:"oracle_service_name"`
	MongoAuthSource   *string    `json:"mongo_auth_source"`
	Listable          *bool      `json:"listable"`
	ViaUID            *uuid.UUID `json:"via_uid"`
	// ClearViaUID, when true, removes the SSH tunnel (direct dial). Distinct
	// from an omitted via_uid, which leaves the tunnel unchanged.
	ClearViaUID bool `json:"clear_via_uid"`
	// SSH bastion secrets (write-only, never returned).
	SSHPrivateKey *string `json:"ssh_private_key"`
	SSHPassphrase *string `json:"ssh_passphrase"`
	// Kubernetes cluster material; see CreateDatabaseRequest. The bearer token
	// is rotated through Password like any other secret.
	K8sCACert                *string `json:"k8s_ca_cert"`
	K8sNamespace             *string `json:"k8s_namespace"`
	K8sInsecureSkipTLSVerify *bool   `json:"k8s_insecure_skip_tls_verify"`
	// K8sResetLearnedCACert forgets the TOFU-learned bundle so the next connect
	// pins afresh. It is the exit from a stale pin when the cluster's CA
	// rotated and you do not have the new bundle to paste; supplying a
	// non-empty k8s_ca_cert clears it too, since a supplied bundle supersedes
	// anything learned.
	K8sResetLearnedCACert bool `json:"k8s_reset_learned_ca_cert"`
	// AccessApproverUserGroupUIDs / QueryApproverUserGroupUIDs replace the
	// server's approver lists wholesale. Omitted (null) leaves them alone; an
	// explicit `[]` clears them, handing the decision back to the server groups
	// and then to admins. Effective immediately, for grant requests already
	// filed and statements already parked — see docs/approvals.md.
	AccessApproverUserGroupUIDs *[]uuid.UUID `json:"access_approver_user_group_uids"`
	QueryApproverUserGroupUIDs  *[]uuid.UUID `json:"query_approver_user_group_uids"`
	// TestConnection asks the API to validate the row by actually dialing it
	// once updated. Opt-in, and never fatal.
	TestConnection bool `json:"test_connection"`
}

// DatabaseResponse represents a database with full details (admin only)
type DatabaseResponse struct {
	UID               uuid.UUID  `json:"uid"`
	Name              string     `json:"name"`
	Description       string     `json:"description"`
	Host              string     `json:"host,omitempty"`
	Port              int        `json:"port,omitempty"`
	DatabaseName      string     `json:"database_name,omitempty"`
	Username          string     `json:"username,omitempty"`
	SSLMode           string     `json:"ssl_mode,omitempty"`
	Protocol          string     `json:"protocol,omitempty"`
	OracleServiceName string     `json:"oracle_service_name,omitempty"`
	MongoAuthSource   string     `json:"mongo_auth_source,omitempty"`
	Listable          bool       `json:"listable"`
	CreatedBy         *uuid.UUID `json:"created_by,omitempty"`
	ViaUID            *uuid.UUID `json:"via_uid,omitempty"`
	// SSHKnownHostKey is the TOFU-pinned bastion host key (read-only). Secrets
	// (private key, passphrase) are never returned.
	SSHKnownHostKey string `json:"ssh_known_host_key,omitempty"`
	// Kubernetes cluster material. Public: the CA bundle is challenge material
	// and the namespace is scope, so both round-trip. The ServiceAccount token
	// never does.
	K8sCACert string `json:"k8s_ca_cert,omitempty"`
	// K8sLearnedCACert is the bundle dbbat pinned itself on first connect, when
	// the row supplied none (read-only). Kept apart from K8sCACert so a client
	// can say which of the two is in force: a supplied bundle always wins.
	K8sLearnedCACert         string `json:"k8s_learned_ca_cert,omitempty"`
	K8sNamespace             string `json:"k8s_namespace,omitempty"`
	K8sInsecureSkipTLSVerify bool   `json:"k8s_insecure_skip_tls_verify,omitempty"`
	// The two approver lists. Always rendered, empty included: an empty list is
	// a meaningful state (fall back to the server groups, then to admins), so
	// omitting it would make "cleared" indistinguishable from "unknown".
	AccessApproverUserGroupUIDs []uuid.UUID `json:"access_approver_user_group_uids"`
	QueryApproverUserGroupUIDs  []uuid.UUID `json:"query_approver_user_group_uids"`
	// ArchiveAfterSeconds and DeleteAfterSeconds are the server's own retention
	// windows: null inherits (server group, then instance), 0 never.
	ArchiveAfterSeconds *int64 `json:"archive_after_seconds"`
	DeleteAfterSeconds  *int64 `json:"delete_after_seconds"`
	// EffectiveRetention is both windows resolved, with where each came from.
	// Present on GET /servers/{uid} only.
	EffectiveRetention *store.ResolvedRetention `json:"effective_retention,omitempty"`
	// ConnectionTest is present only when the request set test_connection.
	ConnectionTest *ConnectionTestResponse `json:"connection_test,omitempty"`
	// OracleServiceNameConflict is present only on an Oracle row whose upstream
	// service name is also claimed by rows pointing at a different host:port —
	// a configuration that makes every connect arriving with the shared service
	// name fail ORA-12514 while each row on its own checks out.
	OracleServiceNameConflict *OracleServiceNameConflictResponse `json:"oracle_service_name_conflict,omitempty"`
}

// DatabaseLimitedResponse represents a database with limited info (non-admin)
type DatabaseLimitedResponse struct {
	UID         uuid.UUID `json:"uid"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
}

// handleCreateDatabase creates a new database configuration
func (s *Server) handleCreateDatabase(c *gin.Context) {
	var req CreateDatabaseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid request: "+err.Error())
		return
	}

	// Check demo mode restrictions
	if s.config != nil {
		if errMsg := s.config.ValidateDemoTarget(req.Username, req.Password, req.Host, req.DatabaseName); errMsg != "" {
			writeError(c, http.StatusForbidden, ErrCodeForbidden, errMsg)
			return
		}
	}

	// Validate and default protocol
	if req.Protocol == "" {
		req.Protocol = store.ProtocolPostgreSQL
	}

	if !isSupportedProtocol(req.Protocol) {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			"protocol must be one of: postgresql, oracle, mysql, mariadb, mongodb, mssql, ssh, kubernetes")
		return
	}

	if msg := s.validateApproverUserGroups(c.Request.Context(),
		req.AccessApproverUserGroupUIDs, req.QueryApproverUserGroupUIDs); msg != "" {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, msg)
		return
	}

	// Port is required (the SQL default was dropped in the MySQL phase 1 migration).
	// Surface a protocol-aware suggestion in the error so the user knows the
	// conventional default for their chosen protocol.
	if req.Port == 0 {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("port is required (suggested default for %s: %d)",
				req.Protocol, defaultPortFor(req.Protocol)))
		return
	}

	// Validate required fields per protocol (mutates req to fill defaults).
	if errMsg := validateCreateProtocolFields(&req); errMsg != "" {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, errMsg)
		return
	}

	currentUser := getCurrentUser(c)

	var oracleServiceName *string
	if req.OracleServiceName != "" {
		oracleServiceName = &req.OracleServiceName
	}

	var protocolData *store.ServerProtocolData
	if req.MongoAuthSource != "" {
		protocolData = &store.ServerProtocolData{MongoDB: &store.MongoDatabaseData{AuthSource: req.MongoAuthSource}}
	}
	if req.Protocol == store.ProtocolSSH && (req.SSHPrivateKey != "" || req.SSHPassphrase != "") {
		if protocolData == nil {
			protocolData = &store.ServerProtocolData{}
		}
		protocolData.SSH = &store.SSHServerData{PrivateKey: req.SSHPrivateKey, Passphrase: req.SSHPassphrase}
	}
	if req.Protocol == store.ProtocolKubernetes {
		if protocolData == nil {
			protocolData = &store.ServerProtocolData{}
		}
		protocolData.Kubernetes = &store.KubernetesServerData{
			CACert:                req.K8sCACert,
			Namespace:             req.K8sNamespace,
			InsecureSkipTLSVerify: req.K8sInsecureSkipTLSVerify,
		}
	}

	listable := true
	if req.Listable != nil {
		listable = *req.Listable
	}
	// Tunnel rows (ssh bastions, kubernetes clusters) are dial paths, never
	// grantable/connectable targets.
	if store.IsTunnelProtocol(req.Protocol) {
		listable = false
	}

	db := &store.Server{
		Name:                        req.Name,
		Description:                 req.Description,
		Host:                        req.Host,
		Port:                        req.Port,
		DatabaseName:                req.DatabaseName,
		Username:                    req.Username,
		Password:                    req.Password,
		SSLMode:                     req.SSLMode,
		Protocol:                    req.Protocol,
		OracleServiceName:           oracleServiceName,
		ViaUID:                      req.ViaUID,
		ProtocolData:                protocolData,
		Listable:                    listable,
		AccessApproverUserGroupUIDs: normalizeUUIDs(req.AccessApproverUserGroupUIDs),
		QueryApproverUserGroupUIDs:  normalizeUUIDs(req.QueryApproverUserGroupUIDs),
		CreatedBy:                   &currentUser.UID,
	}

	result, err := s.store.CreateServer(c.Request.Context(), db, s.encryptionKey)
	if err != nil {
		s.writeCreateServerError(c, err)
		return
	}

	// Log audit event
	details, _ := json.Marshal(map[string]interface{}{
		"name": result.Name,
		"host": result.Host,
		"port": result.Port,
	})
	_ = s.store.LogAuditEvent(c.Request.Context(), &store.AuditEvent{
		EventType:   "database.created",
		PerformedBy: &currentUser.UID,
		Details:     details,
	})

	resp := toDatabaseResponse(result)
	resp.ConnectionTest = s.maybeInlineConnectionTest(c, req.TestConnection, result.UID)
	// Creating the *second* spelling of one host behind a shared Oracle service
	// name is the moment the trap is laid, so it is also the moment to say so.
	s.attachOracleServiceNameConflict(c.Request.Context(), &resp)

	successResponse(c, resp)
}

// writeCreateServerError maps a CreateServer store error to the appropriate
// HTTP status/error code, falling back to a generic 500.
func (s *Server) writeCreateServerError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrTargetMatchesStorage):
		writeError(c, http.StatusBadRequest, ErrCodeTargetMatchesSelf, "target database cannot match DBBat storage database")
	case errors.Is(err, store.ErrServerViaNotSSH) || errors.Is(err, store.ErrServerViaCycle):
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, err.Error())
	case errors.Is(err, store.ErrServerNameConflict):
		writeError(c, http.StatusConflict, ErrCodeDuplicateName, err.Error())
	case errors.Is(err, store.ErrServerNameInvalid):
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, err.Error())
	default:
		writeInternalError(c, s.logger, err, "failed to create database")
	}
}

// writeUpdateServerError maps an UpdateServer store error to the appropriate
// HTTP status/error code, falling back to a generic 500. The create path's twin
// is writeCreateServerError; the two agree on the name errors deliberately —
// a rename is validated exactly like a creation.
func (s *Server) writeUpdateServerError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrTargetMatchesStorage):
		writeError(c, http.StatusBadRequest, ErrCodeTargetMatchesSelf, "target database cannot match DBBat storage database")
	case errors.Is(err, store.ErrServerNotFound):
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
	case errors.Is(err, store.ErrServerViaNotSSH) || errors.Is(err, store.ErrServerViaCycle):
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, err.Error())
	case errors.Is(err, store.ErrServerNameInvalid):
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, err.Error())
	// A name held by another live server is a 409 naming the reason, never a
	// 500. The name of a deleted server is free (servers_name_active_uq).
	case errors.Is(err, store.ErrServerNameConflict):
		writeError(c, http.StatusConflict, ErrCodeDuplicateName, err.Error())
	default:
		writeInternalError(c, s.logger, err, "failed to update database")
	}
}

// handleListDatabases lists databases based on user role.
// Admins receive all databases (including non-listable) with full details.
// All other authenticated users receive only listable databases with limited details.
func (s *Server) handleListDatabases(c *gin.Context) {
	currentUser := getCurrentUser(c)

	// Admin sees full details for every database, including non-listable ones.
	if currentUser.IsAdmin() {
		databases, err := s.store.ListServers(c.Request.Context())
		if err != nil {
			writeInternalError(c, s.logger, err, "failed to list databases")
			return
		}
		response := make([]DatabaseResponse, len(databases))
		for i, db := range databases {
			response[i] = toDatabaseResponse(&db)
		}
		s.attachOracleServiceNameConflicts(c.Request.Context(), response)
		successResponse(c, gin.H{"databases": response})
		return
	}

	// Non-admin: only listable databases, limited response (no host/port/creds).
	databases, err := s.store.ListListableServers(c.Request.Context())
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list databases")
		return
	}
	response := make([]DatabaseLimitedResponse, len(databases))
	for i, db := range databases {
		response[i] = toDatabaseLimitedResponse(&db)
	}
	successResponse(c, gin.H{"databases": response})
}

// handleGetDatabase retrieves a specific database based on user role
func (s *Server) handleGetDatabase(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid database UID")
		return
	}

	currentUser := getCurrentUser(c)

	db, err := s.store.GetServerByUID(c.Request.Context(), uid)
	if err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
		return
	}

	// Admin sees full details
	if currentUser.IsAdmin() {
		resp := toDatabaseResponse(db)
		s.attachOracleServiceNameConflict(c.Request.Context(), &resp)

		if effective, err := s.effectiveRetention(c, db.UID); err != nil {
			s.logger.WarnContext(c.Request.Context(), "failed to resolve effective retention", "error", err)
		} else {
			resp.EffectiveRetention = effective
		}

		successResponse(c, resp)

		return
	}

	// Viewer sees limited info
	if currentUser.IsViewer() {
		successResponse(c, toDatabaseLimitedResponse(db))
		return
	}

	// Connector can only see databases they have grants for
	if currentUser.IsConnector() {
		grant, err := s.store.GetActiveGrant(c.Request.Context(), currentUser.UID, uid)
		if err != nil || grant == nil {
			writeError(c, http.StatusForbidden, ErrCodeForbidden, "no access to this database")
			return
		}
		successResponse(c, toDatabaseLimitedResponse(db))
		return
	}

	writeError(c, http.StatusForbidden, ErrCodeForbidden, "no access to this database")
}

// validateDemoModeUpdate checks if a database update is allowed in demo mode.
// Returns an error message if validation fails, empty string if allowed.
func (s *Server) validateDemoModeUpdate(db *store.Server, req UpdateDatabaseRequest) string {
	if s.config == nil || !s.config.IsDemoMode() {
		return ""
	}

	// No credential changes, no validation needed
	if req.Username == nil && req.Password == nil && req.Host == nil && req.DatabaseName == nil {
		return ""
	}

	target := s.config.GetDemoTarget()
	if target == nil {
		return ""
	}

	// Compute effective values
	username := db.Username
	if req.Username != nil {
		username = *req.Username
	}
	host := db.Host
	if req.Host != nil {
		host = *req.Host
	}
	database := db.DatabaseName
	if req.DatabaseName != nil {
		database = *req.DatabaseName
	}

	errorMsg := fmt.Sprintf("you can only use %s:%s@%s/%s in demo mode", target.Username, target.Password, target.Host, target.Server)

	// If password is being changed, validate full credentials
	if req.Password != nil {
		if errMsg := s.config.ValidateDemoTarget(username, *req.Password, host, database); errMsg != "" {
			return errMsg
		}
		return ""
	}

	// Validate individual fields against demo target
	if req.Username != nil && username != target.Username {
		return errorMsg
	}
	if req.Host != nil && host != target.Host {
		return errorMsg
	}
	if req.DatabaseName != nil && database != target.Server {
		return errorMsg
	}

	return ""
}

// handleUpdateDatabase updates a database
func (s *Server) handleUpdateDatabase(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid database UID")
		return
	}

	var req UpdateDatabaseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid request: "+err.Error())
		return
	}

	// Check demo mode restrictions if credentials are being updated
	if s.config != nil && s.config.IsDemoMode() && (req.Username != nil || req.Password != nil || req.Host != nil || req.DatabaseName != nil) {
		db, err := s.store.GetServerByUID(c.Request.Context(), uid)
		if err != nil {
			writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
			return
		}
		if errMsg := s.validateDemoModeUpdate(db, req); errMsg != "" {
			writeError(c, http.StatusForbidden, ErrCodeForbidden, errMsg)
			return
		}
	}

	// Per-protocol validation, which the update path used to skip entirely —
	// leaving PUT able to reach states POST rejects (a kubernetes row with
	// neither a CA bundle nor the explicit insecure flag, or any protocol
	// string at all).
	current, err := s.store.GetServerByUID(c.Request.Context(), uid)
	if err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
		return
	}

	if errMsg := validateUpdateProtocolFields(current, &req); errMsg != "" {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, errMsg)
		return
	}

	if blocked, err := s.protocolChangeRefused(c, current, &req); err != nil {
		writeInternalError(c, s.logger, err, "failed to check the server's history")

		return
	} else if blocked {
		return
	}

	if msg := s.validateApproverUserGroups(c.Request.Context(),
		derefUUIDs(req.AccessApproverUserGroupUIDs), derefUUIDs(req.QueryApproverUserGroupUIDs)); msg != "" {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, msg)
		return
	}

	if !s.retentionEditAllowed(c, req.ArchiveAfterSeconds, req.DeleteAfterSeconds, current) {
		return
	}

	updates := store.ServerUpdate{
		ArchiveAfter:      req.ArchiveAfterSeconds,
		DeleteAfter:       req.DeleteAfterSeconds,
		Name:              req.Name,
		Description:       req.Description,
		Host:              req.Host,
		Port:              req.Port,
		DatabaseName:      req.DatabaseName,
		Username:          req.Username,
		Password:          req.Password,
		SSLMode:           req.SSLMode,
		Protocol:          req.Protocol,
		OracleServiceName: req.OracleServiceName,
		MongoAuthSource:   req.MongoAuthSource,
		Listable:          req.Listable,
		ViaUID:            req.ViaUID,
		ClearViaUID:       req.ClearViaUID,
		SSHPrivateKey:     req.SSHPrivateKey,
		SSHPassphrase:     req.SSHPassphrase,

		K8sCACert:                req.K8sCACert,
		K8sNamespace:             req.K8sNamespace,
		K8sInsecureSkipTLSVerify: req.K8sInsecureSkipTLSVerify,
		K8sClearLearnedCACert:    req.K8sResetLearnedCACert,

		AccessApproverUserGroupUIDs: req.AccessApproverUserGroupUIDs,
		QueryApproverUserGroupUIDs:  req.QueryApproverUserGroupUIDs,
	}

	completed, err := s.store.UpdateServerCompleting(c.Request.Context(), uid, updates, s.encryptionKey)
	if err != nil {
		s.writeUpdateServerError(c, err)

		return
	}

	s.wakeRetentionIfEdited(req.ArchiveAfterSeconds, req.DeleteAfterSeconds)

	// Log audit event
	currentUser := getCurrentUser(c)

	// An access approver list emptied while a request waited only on this
	// server's level completes it, in the update's own transaction.
	s.announceEditCompletions(c.Request.Context(), completed, currentUser, "database.updated")
	details, _ := json.Marshal(map[string]interface{}{
		"database_uid":   uid,
		"updated_fields": redactUpdateForAudit(req),
	})
	_ = s.store.LogAuditEvent(c.Request.Context(), &store.AuditEvent{
		EventType:   "database.updated",
		PerformedBy: &currentUser.UID,
		Details:     details,
	})

	if test := s.maybeInlineConnectionTest(c, req.TestConnection, uid); test != nil {
		successResponse(c, gin.H{
			"message": "database updated", "connection_test": test, "completed_grant_requests": len(completed),
		})

		return
	}

	successResponse(c, gin.H{"message": "database updated", "completed_grant_requests": len(completed)})
}

// handleDeleteDatabase deletes a database
func (s *Server) handleDeleteDatabase(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid database UID")
		return
	}

	// Check demo mode restrictions
	if s.config != nil && s.config.IsDemoMode() {
		db, err := s.store.GetServerByUID(c.Request.Context(), uid)
		if err == nil && db.Name == "demo_db" {
			writeError(c, http.StatusForbidden, ErrCodeForbidden, "cannot delete the demo database in demo mode")
			return
		}
	}

	if err := s.store.DeleteServer(c.Request.Context(), uid); err != nil {
		writeInternalError(c, s.logger, err, "failed to delete database")
		return
	}

	// Log audit event
	currentUser := getCurrentUser(c)
	details, _ := json.Marshal(map[string]interface{}{
		"database_uid": uid,
	})
	_ = s.store.LogAuditEvent(c.Request.Context(), &store.AuditEvent{
		EventType:   "database.deleted",
		PerformedBy: &currentUser.UID,
		Details:     details,
	})

	successResponse(c, gin.H{"message": "database deleted"})
}

// handleGetDatabaseConnection returns a connection URL template for a database.
//   - Admin: always 200.
//   - Non-admin: 200 if at least one active grant exists; 404 otherwise (avoid leaking existence).
//   - Protocol disabled (port 0): 409.
func (s *Server) handleGetDatabaseConnection(c *gin.Context) {
	uid, err := uuid.Parse(c.Param("uid"))
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid database UID")
		return
	}

	ctx := c.Request.Context()
	currentUser := getCurrentUser(c)

	db, err := s.store.GetServerByUID(ctx, uid)
	if err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
		return
	}

	// Non-admins: return 404 unless they have an active grant (avoid 403 leaking existence).
	if !currentUser.IsAdmin() {
		grants, err := s.store.ListGrants(ctx, store.GrantFilter{
			UserID:     &currentUser.UID,
			DatabaseID: &uid,
			ActiveOnly: true,
		})
		if err != nil || len(grants) == 0 {
			writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")
			return
		}
	}

	pe, _ := s.store.GetPublicEndpoints(ctx)
	var endpoints store.ResolvedEndpoints
	if s.config != nil {
		endpoints = store.ResolvePublicEndpoints(pe, s.config)
	}

	info, ok := BuildConnectionURL(db, currentUser, endpoints, "")
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "proxy for this protocol is disabled"})
		return
	}

	c.JSON(http.StatusOK, info)
}

// toDatabaseResponse converts a Server to a DatabaseResponse (admin only, without password)
func toDatabaseResponse(db *store.Server) DatabaseResponse {
	var oracleServiceName string
	if db.OracleServiceName != nil {
		oracleServiceName = *db.OracleServiceName
	}

	var mongoAuthSource string
	if data := db.MongoData(); data != nil {
		mongoAuthSource = data.AuthSource
	}

	var knownHostKey string
	if sd := db.SSHData(); sd != nil {
		knownHostKey = sd.KnownHostKey
	}

	var k8sCACert, k8sLearnedCACert, k8sNamespace string
	var k8sInsecure bool
	if kd := db.KubernetesData(); kd != nil {
		k8sCACert = kd.CACert
		k8sLearnedCACert = kd.LearnedCACert
		k8sNamespace = kd.Namespace
		k8sInsecure = kd.InsecureSkipTLSVerify
	}

	return DatabaseResponse{
		UID:               db.UID,
		Name:              db.Name,
		Description:       db.Description,
		Host:              db.Host,
		Port:              db.Port,
		DatabaseName:      db.DatabaseName,
		Username:          db.Username,
		SSLMode:           db.SSLMode,
		Protocol:          db.Protocol,
		OracleServiceName: oracleServiceName,
		MongoAuthSource:   mongoAuthSource,
		Listable:          db.Listable,
		CreatedBy:         db.CreatedBy,
		ViaUID:            db.ViaUID,
		SSHKnownHostKey:   knownHostKey,

		K8sCACert:                k8sCACert,
		K8sLearnedCACert:         k8sLearnedCACert,
		K8sNamespace:             k8sNamespace,
		K8sInsecureSkipTLSVerify: k8sInsecure,

		AccessApproverUserGroupUIDs: normalizeUUIDs(db.AccessApproverUserGroupUIDs),
		QueryApproverUserGroupUIDs:  normalizeUUIDs(db.QueryApproverUserGroupUIDs),

		ArchiveAfterSeconds: db.ArchiveAfterSeconds,
		DeleteAfterSeconds:  db.DeleteAfterSeconds,
	}
}

// handleListSSHServers lists SSH bastion rows (admin only). These are excluded
// from the regular database listing and every grantable/connectable target
// context; they appear only here, for management and the "via SSH server"
// selector.
func (s *Server) handleListSSHServers(c *gin.Context) {
	servers, err := s.store.ListSSHServers(c.Request.Context())
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list ssh servers")
		return
	}
	response := make([]DatabaseResponse, len(servers))
	for i := range servers {
		response[i] = toDatabaseResponse(&servers[i])
	}
	successResponse(c, gin.H{"servers": response})
}

// handleListTunnelServers lists every dial-path row — SSH bastions and
// Kubernetes clusters — for the "via" selector (admin only).
//
// It exists alongside /ssh-servers rather than replacing it because the two
// answer different questions: /ssh-servers is the bastion management view,
// while a target's via_uid may point at either kind.
func (s *Server) handleListTunnelServers(c *gin.Context) {
	servers, err := s.store.ListTunnelServers(c.Request.Context())
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to list tunnel servers")
		return
	}
	response := make([]DatabaseResponse, len(servers))
	for i := range servers {
		response[i] = toDatabaseResponse(&servers[i])
	}
	successResponse(c, gin.H{"servers": response})
}

// toDatabaseLimitedResponse converts a Server to a limited response (non-admin)
func toDatabaseLimitedResponse(db *store.Server) DatabaseLimitedResponse {
	return DatabaseLimitedResponse{
		UID:         db.UID,
		Name:        db.Name,
		Description: db.Description,
	}
}

// validateCreateProtocolFields validates and defaults the per-protocol fields
// of a create request in place, returning an error message (empty when valid).
func validateCreateProtocolFields(req *CreateDatabaseRequest) string {
	if errMsg := validateSSLMode(req.SSLMode); errMsg != "" {
		return errMsg
	}

	if errMsg := validateOracleSSLMode(req.Protocol, req.SSLMode); errMsg != "" {
		return errMsg
	}

	switch req.Protocol {
	case store.ProtocolSSH:
		// SSH bastions have no database_name/ssl_mode; they need a private key
		// or a password to authenticate to the bastion.
		if req.SSHPrivateKey == "" && req.Password == "" {
			return "ssh_private_key or password is required for ssh servers"
		}
	case store.ProtocolKubernetes:
		// A cluster row authenticates with one thing only: a long-lived
		// ServiceAccount bearer token, sent in the password field.
		if req.Password == "" {
			return "password (the service account bearer token) is required for kubernetes servers"
		}
		// k8s_ca_cert is deliberately *not* required. A row that supplies none
		// gets a trust-on-first-use pin: the dialer learns the API server's CA
		// on first connect and verifies against it from then on. It never falls
		// back to the host's system trust store, so leaving it blank is a
		// weaker but still closed configuration, not an open one.
		if req.K8sNamespace == "" {
			return "k8s_namespace is required for kubernetes servers"
		}
	case store.ProtocolOracle:
		if req.OracleServiceName == "" && req.DatabaseName == "" {
			return "oracle_service_name or database_name is required for Oracle databases"
		}
		if req.OracleServiceName == "" {
			req.OracleServiceName = req.DatabaseName
		}
	default:
		if req.DatabaseName == "" {
			return "database_name is required for " + req.Protocol + " databases"
		}
		if req.SSLMode == "" {
			req.SSLMode = "prefer"
		}
	}
	return ""
}

// validateSSLMode rejects an ssl_mode PlanFor does not recognize, so a typo such
// as "verify-ful" is refused instead of being stored and shown as a verifying
// mode. The empty string is accepted: it means prefer.
func validateSSLMode(mode string) string {
	if upstream.IsKnownSSLMode(mode) {
		return ""
	}

	return "ssl_mode must be one of: " + strings.Join(upstream.SSLModes(), ", ")
}

// validateOracleSSLMode refuses the ssl_modes an Oracle row cannot honor: the
// proxy relays the client's TNS Connect over a plain socket whatever the row
// says, so require/verify-* would be a fail-open setting (and a green
// connectivity check would prove more than a real session does).
func validateOracleSSLMode(protocol, mode string) string {
	if protocol != store.ProtocolOracle {
		return ""
	}

	switch mode {
	case "require", "verify-ca", "verify-full":
		return "ssl_mode " + mode + " is not supported for Oracle: dbbat does not encrypt the " +
			"Oracle upstream leg (use network encryption on the Oracle server, or a tunnel); " +
			"use disable, allow or prefer"
	}

	return ""
}

// validateUpdateProtocolFields validates an update against the row it will
// produce, returning an error message (empty when valid).
//
// It exists because the create path's validation used to be the only one: PUT
// could set any protocol string, so the check is written against the
// *resulting* values (request field, falling back to the stored one) rather
// than against what the request happens to mention.
//
// It no longer refuses a kubernetes row that blanks its CA bundle without
// setting the insecure flag: that row now gets a trust-on-first-use pin
// instead. What has not changed is that "no CA" never means "the host's system
// trust store" — the dialer refuses that, whatever this function allows.
func validateUpdateProtocolFields(current *store.Server, req *UpdateDatabaseRequest) string {
	protocol := current.Protocol
	if req.Protocol != nil {
		protocol = *req.Protocol
	}

	if !isSupportedProtocol(protocol) {
		return "protocol must be one of: postgresql, oracle, mysql, mariadb, mongodb, mssql, ssh, kubernetes"
	}

	if req.SSLMode != nil {
		if errMsg := validateSSLMode(*req.SSLMode); errMsg != "" {
			return errMsg
		}
	}

	// Refuse on a new ssl_mode, or on a protocol change that would carry the
	// stored one onto an Oracle row. An existing Oracle row that is merely
	// edited keeps working: the connectivity check warns about it instead.
	switch {
	case req.SSLMode != nil:
		if errMsg := validateOracleSSLMode(protocol, *req.SSLMode); errMsg != "" {
			return errMsg
		}
	case protocol != current.Protocol:
		if errMsg := validateOracleSSLMode(protocol, current.SSLMode); errMsg != "" {
			return errMsg
		}
	}

	if protocol != store.ProtocolKubernetes {
		return ""
	}

	stored := current.KubernetesData()
	if stored == nil {
		stored = &store.KubernetesServerData{}
	}

	namespace := stored.Namespace
	if req.K8sNamespace != nil {
		namespace = *req.K8sNamespace
	}

	if namespace == "" {
		return "k8s_namespace is required for kubernetes servers"
	}

	return ""
}

// protocolChangeRefused enforces the one edit a server row does not get: its
// protocol, once anything hangs off the row.
//
// Every other field on a server is a correction — a host that moved, a
// password that rotated, a database renamed upstream. The protocol is not: a
// row that was PostgreSQL and is now Oracle is a *different server*, and every
// grant anchored on its uid, every connection in the ledger and every query
// chain underneath it would silently re-label themselves as having been
// against that other thing. The UI's edit form leaves the field out entirely;
// this is the same invariant enforced where an API key can also reach it.
//
// A pristine row — no grant ever issued, no session ever opened — is still
// free to change protocol: nothing has been said about it yet, so nothing is
// re-labeled. That is what keeps "I picked the wrong protocol in the create
// dialog" a one-click fix rather than a delete-and-recreate.
//
// Returns true when it has already written the response.
func (s *Server) protocolChangeRefused(c *gin.Context, current *store.Server, req *UpdateDatabaseRequest) (bool, error) {
	if req.Protocol == nil || *req.Protocol == current.Protocol {
		return false, nil
	}

	used, err := s.store.ServerHasHistory(c.Request.Context(), current.UID)
	if err != nil {
		return false, err
	}

	if !used {
		return false, nil
	}

	writeError(c, http.StatusConflict, ErrCodeConflict, fmt.Sprintf(
		"cannot change the protocol of %q from %s to %s: grants or connections already reference this server, "+
			"and changing its protocol would re-label that history as having been against a different target. "+
			"Create a new server instead.",
		current.Name, current.Protocol, *req.Protocol))

	return true, nil
}

// handleGetServerReferences reports what an edit to this server row moves: the
// live grants that would reach the new target on the next connect, and the
// server groups whose scope carries the row along.
//
// It exists so the edit dialog can warn *before* the save rather than after —
// editing host/port/database name re-points every grant already covering the
// row, with no re-issue and no approval, exactly the way server-group
// membership widens live grants. Admin-only: the numbers describe who holds
// access, which is not a non-admin's business.
func (s *Server) handleGetServerReferences(c *gin.Context) {
	uid, err := parseUIDParam(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid database UID")

		return
	}

	if _, err := s.store.GetServerByUID(c.Request.Context(), uid); err != nil {
		writeError(c, http.StatusNotFound, ErrCodeNotFound, "database not found")

		return
	}

	refs, err := s.store.GetServerReferences(c.Request.Context(), uid)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to compute the server's references")

		return
	}

	// With ?access_approver_user_group_uids=<csv> (empty for "nobody"), also
	// report the pending grant requests saving that list would complete.
	wouldComplete := make([]pendingCompletionResponse, 0)

	if proposed, present, ok := parseUIDListQuery(c, "access_approver_user_group_uids"); !ok {
		writeError(c, http.StatusBadRequest, ErrCodeValidationError, "invalid access_approver_user_group_uids")

		return
	} else if present {
		preview, err := s.store.PreviewServerAccessApproversEdit(c.Request.Context(), uid, proposed)
		if err != nil {
			writeInternalError(c, s.logger, err, "failed to preview the approver edit")

			return
		}

		wouldComplete = s.describeCompletions(c.Request.Context(), preview)
	}

	successResponse(c, gin.H{
		"active_grants":                 refs.ActiveGrants,
		"server_groups":                 refs.ServerGroups,
		"would_complete_grant_requests": wouldComplete,
	})
}

// redactUpdateForAudit returns a copy of an update request safe to persist in
// the audit log: the secret-bearing fields (database password, SSH private key,
// SSH passphrase) are replaced by a boolean "this field was changed" marker.
// The audit record needs to know *that* a credential was rotated, never what
// it was rotated to.
func redactUpdateForAudit(req UpdateDatabaseRequest) map[string]any {
	out := map[string]any{}

	addPtr := func(key string, value any, set bool) {
		if set {
			out[key] = value
		}
	}

	// A rename is the most consequential non-secret edit on the row — it moves
	// the connection target every client types — so the new name is recorded in
	// full. It is a public identifier, not a credential.
	addPtr("name", req.Name, req.Name != nil)
	addPtr("description", req.Description, req.Description != nil)
	addPtr("host", req.Host, req.Host != nil)
	addPtr("port", req.Port, req.Port != nil)
	addPtr("database_name", req.DatabaseName, req.DatabaseName != nil)
	addPtr("username", req.Username, req.Username != nil)
	addPtr("ssl_mode", req.SSLMode, req.SSLMode != nil)
	addPtr("protocol", req.Protocol, req.Protocol != nil)
	addPtr("oracle_service_name", req.OracleServiceName, req.OracleServiceName != nil)
	addPtr("mongo_auth_source", req.MongoAuthSource, req.MongoAuthSource != nil)
	addPtr("listable", req.Listable, req.Listable != nil)
	addPtr("via_uid", req.ViaUID, req.ViaUID != nil)
	addPtr("k8s_ca_cert", req.K8sCACert, req.K8sCACert != nil)
	addPtr("k8s_namespace", req.K8sNamespace, req.K8sNamespace != nil)
	addPtr("k8s_insecure_skip_tls_verify", req.K8sInsecureSkipTLSVerify, req.K8sInsecureSkipTLSVerify != nil)
	// Approver lists are recorded in full, not as a "changed" marker: who may
	// decide is the audit-relevant fact, and the value is not a secret.
	addPtr("access_approver_user_group_uids", req.AccessApproverUserGroupUIDs,
		req.AccessApproverUserGroupUIDs != nil)
	addPtr("query_approver_user_group_uids", req.QueryApproverUserGroupUIDs,
		req.QueryApproverUserGroupUIDs != nil)

	if req.K8sResetLearnedCACert {
		out["k8s_reset_learned_ca_cert"] = true
	}

	if req.ClearViaUID {
		out["clear_via_uid"] = true
	}

	if req.Password != nil {
		out["password_changed"] = true
	}

	if req.SSHPrivateKey != nil {
		out["ssh_private_key_changed"] = true
	}

	if req.SSHPassphrase != nil {
		out["ssh_passphrase_changed"] = true
	}

	return out
}

// isSupportedProtocol reports whether the given protocol is one the proxy
// can serve. Kept as a helper so the create + update paths share one source
// of truth for the enum.
func isSupportedProtocol(protocol string) bool {
	switch protocol {
	case store.ProtocolPostgreSQL, store.ProtocolOracle, store.ProtocolMySQL, store.ProtocolMariaDB,
		store.ProtocolMongoDB, store.ProtocolMSSQL, store.ProtocolSSH, store.ProtocolKubernetes:
		return true
	default:
		return false
	}
}

// defaultPortFor returns the conventional default TCP port for each protocol.
// Used only to suggest a value in API error messages — the API itself never
// auto-fills the port silently.
func defaultPortFor(protocol string) int {
	switch protocol {
	case store.ProtocolPostgreSQL:
		return 5432
	case store.ProtocolOracle:
		return 1521
	case store.ProtocolMySQL, store.ProtocolMariaDB:
		return 3306
	case store.ProtocolMongoDB:
		// MongoDB's standard target port. The proxy listener defaults to 27018
		// to avoid clashing with a local mongod, but Server.Port is the
		// upstream target's port, which conventionally is 27017.
		return 27017
	case store.ProtocolMSSQL:
		// SQL Server's standard target port. The proxy listener defaults to
		// 1434 to avoid clashing with a local instance; Server.Port is the
		// upstream target's.
		return 1433
	case store.ProtocolSSH:
		return 22
	case store.ProtocolKubernetes:
		// The Kubernetes API server's port is the row's Port; 443 is what a
		// managed control plane fronts, 6443 what a self-hosted one usually
		// binds. 443 is the safer suggestion.
		return 443
	default:
		return 0
	}
}
