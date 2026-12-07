package config

import (
	"strconv"
	"strings"
)

// DefaultUsageURL is where the anonymous daily usage ping goes. The receiver is
// the open-source github.com/fclairamb/install-pings, shared with SolidPing:
// the product is the last path segment but one, not the hostname.
const DefaultUsageURL = "https://usage.dbbat.com/v1/dbbat/pings"

// EnvUsageOptOut turns the usage ping off. Read by hand rather than through
// koanf, so it has no config-file key: opting out is an environment decision,
// visible in the deployment manifest.
const EnvUsageOptOut = "DBB_I_USE_BUT_DONT_WANT_TO_HELP"

// UsageConfig configures the anonymous daily usage ping (internal/usage).
type UsageConfig struct {
	// URL is the receiver (DBB_USAGE_URL). Defaults to DefaultUsageURL; point it
	// at your own install-pings to keep the pings in-house.
	URL string `koanf:"url"`

	// OptOut is true when DBB_I_USE_BUT_DONT_WANT_TO_HELP asks for no ping.
	// Filled by Load, never from a config file.
	OptOut bool `koanf:"-"`
}

// usageOptOut reads the opt-out variable. It never fails open: an empty value
// keeps the ping on, a boolean is honored, and anything else that is not a
// boolean ("yes", "please") is taken as the operator's wish to opt out.
func usageOptOut(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}

	v, err := strconv.ParseBool(raw)
	if err != nil {
		return true
	}

	return v
}
