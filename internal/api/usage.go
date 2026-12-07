package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/usage"
)

// usageResponse is GET /instance/usage: the anonymous usage ping's state and
// the exact payload it sends.
type usageResponse struct {
	Enabled        bool         `json:"enabled"`
	DisabledReason string       `json:"disabled_reason,omitempty"`
	Endpoint       string       `json:"endpoint"`
	OptOutEnvVar   string       `json:"opt_out_env_var"`
	NextPingAt     *time.Time   `json:"next_ping_at,omitempty"`
	LastSentAt     *time.Time   `json:"last_sent_at,omitempty"`
	LastStatus     string       `json:"last_status,omitempty"`
	Payload        usage.Report `json:"payload"`
}

// handleGetInstanceUsage shows an admin what the usage ping sends. The payload
// is built by the same function the ping uses, and is returned even when the
// ping is off, so an operator can see what they are refusing. It never creates
// the identity: an install whose ping is off has no installUid.
func (s *Server) handleGetInstanceUsage(c *gin.Context) {
	ctx := c.Request.Context()

	enabled, reason := usage.Enabled(s.config)

	state, err := s.store.GetUsageState(ctx)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to read the usage ping state")
		return
	}

	report, err := usage.Build(ctx, s.store, s.config)
	if err != nil {
		writeInternalError(c, s.logger, err, "failed to build the usage report")
		return
	}

	resp := usageResponse{
		Enabled:        enabled,
		DisabledReason: reason,
		Endpoint:       s.config.Usage.URL,
		OptOutEnvVar:   config.EnvUsageOptOut,
		LastSentAt:     state.LastSentAt,
		LastStatus:     state.LastStatus,
		Payload:        report,
	}
	if enabled {
		resp.NextPingAt = state.NextPingAt
	}

	c.JSON(http.StatusOK, resp)
}
