package shared

import (
	"errors"

	"github.com/fclairamb/dbbat/internal/store"
)

// ErrNotConnector refuses a proxy session to an account that does not hold the
// "connector" role.
//
// The role is what an administrator removes to stop someone from reaching any
// database, durably and in one click: revoking a grant only lasts until the
// next grant request, which an auto-approved grant definition (or an AI agent
// looping on the API) turns into seconds. So the proxy refuses the account
// itself, whatever grants it holds.
var ErrNotConnector = errors.New("access denied: this account is not allowed to connect to databases (missing connector role)")

// RequireConnector returns ErrNotConnector unless user holds the connector role.
//
// Every protocol front-end calls it once the account is known, before it
// resolves the target or looks a grant up. The MCP endpoint needs no call of
// its own: it executes statements by dialing these same listeners as the API
// key's owner.
func RequireConnector(user *store.User) error {
	if user == nil || !user.IsConnector() {
		return ErrNotConnector
	}

	return nil
}
