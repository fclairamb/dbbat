package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageOptOut(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"":      false,
		"  ":    false,
		"false": false,
		"0":     false,
		"true":  true,
		"1":     true,
		"TRUE":  true,
		"yes":   true, // not a boolean: never fail open
		"nope":  true,
	}

	for raw, want := range cases {
		assert.Equal(t, want, usageOptOut(raw), "value %q", raw)
	}
}

func TestUsageConfigFromEnv(t *testing.T) {
	t.Setenv("DBB_DSN", "postgres://x:x@localhost/x")
	t.Setenv("DBB_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv(EnvUsageOptOut, "")

	cfg, err := Load(LoadOptions{})
	require.NoError(t, err)
	assert.Equal(t, DefaultUsageURL, cfg.Usage.URL)
	assert.False(t, cfg.Usage.OptOut)

	t.Setenv("DBB_USAGE_URL", "https://pings.example.com/v1/dbbat/pings")
	t.Setenv(EnvUsageOptOut, "true")

	cfg, err = Load(LoadOptions{})
	require.NoError(t, err)
	assert.Equal(t, "https://pings.example.com/v1/dbbat/pings", cfg.Usage.URL)
	assert.True(t, cfg.Usage.OptOut)
}
