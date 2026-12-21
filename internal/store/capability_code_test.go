package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedOAuthState reads the raw state column of an oauth_states row, the way
// anyone with read access to the store would see it.
func storedOAuthState(t *testing.T, s *Store, uid uuid.UUID) string {
	t.Helper()

	var state string
	require.NoError(t, s.db.NewSelect().
		Model((*OAuthState)(nil)).
		Column("state").
		Where("uid = ?", uid).
		Scan(context.Background(), &state))

	return state
}

// TestDeviceCodeIsNotStoredInClear: the device code unlocks the API key the
// row parks once the user approves, so a reader of the store must not find it
// there, and the value it does find must not work as a device code.
func TestDeviceCodeIsNotStoredInClear(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	deviceCode := "device-" + uuid.NewString()
	userCode := "HASH" + uuid.NewString()[:4]
	req, err := s.CreateDeviceAuthRequest(ctx, "cli", deviceCode, userCode)
	require.NoError(t, err)

	stored := storedOAuthState(t, s, req.UID)
	assert.NotEqual(t, deviceCode, stored)
	assert.NotContains(t, stored, deviceCode)

	encKey := []byte("encrypted-api-key")
	require.NoError(t, s.RespondToDeviceAuthByUserCode(ctx, userCode, uuid.New(), true, encKey, "dbb_pref"))

	// The stored value, replayed as a device code, finds nothing.
	_, _, err = s.PollDeviceAuthToken(ctx, stored)
	require.ErrorIs(t, err, ErrDeviceAuthNotFound)

	// The real device code still gets the key.
	got, key, err := s.PollDeviceAuthToken(ctx, deviceCode)
	require.NoError(t, err)
	assert.Equal(t, DeviceAuthStatusApproved, got.Status)
	assert.Equal(t, encKey, key)
}

// TestLoginExchangeCodeIsNotStoredInClear is the same pair for the one-time
// code that unlocks a freshly created web session.
func TestLoginExchangeCodeIsNotStoredInClear(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	exchangeUID := uuid.New()
	code := "exchange-" + uuid.NewString()
	userID := uuid.New()
	require.NoError(t, s.CreateLoginExchange(ctx, exchangeUID, code, userID, []byte("ciphertext")))

	stored := storedOAuthState(t, s, exchangeUID)
	assert.NotEqual(t, code, stored)
	assert.NotContains(t, stored, code)

	_, _, replayed, err := s.ConsumeLoginExchange(ctx, stored)
	require.ErrorIs(t, err, ErrLoginExchangeNotFound)
	assert.Nil(t, replayed)

	gotUID, gotUser, encrypted, err := s.ConsumeLoginExchange(ctx, code)
	require.NoError(t, err)
	assert.Equal(t, exchangeUID, gotUID)
	assert.Equal(t, userID, gotUser)
	assert.Equal(t, []byte("ciphertext"), encrypted)
}

// TestCapabilityCodeHashIsKeyedAndProviderBound: the hash depends on DBB_KEY
// (a store under another key cannot compute it) and on the provider (a device
// code can never match a login exchange row).
func TestCapabilityCodeHashIsKeyedAndProviderBound(t *testing.T) {
	t.Parallel()

	keyed := &Store{codeKey: []byte("key-one-key-one-key-one-key-one!")}
	other := &Store{codeKey: []byte("key-two-key-two-key-two-key-two!")}
	keyless := &Store{}

	h := keyed.hashCapabilityCode(DeviceAuthProvider, "code")
	assert.Len(t, h, 64)
	assert.Equal(t, h, keyed.hashCapabilityCode(DeviceAuthProvider, "code"))
	assert.NotEqual(t, h, other.hashCapabilityCode(DeviceAuthProvider, "code"))
	assert.NotEqual(t, h, keyless.hashCapabilityCode(DeviceAuthProvider, "code"))
	assert.NotEqual(t, h, keyed.hashCapabilityCode(LoginExchangeProvider, "code"))
	assert.NotEqual(t, "code", keyless.hashCapabilityCode(DeviceAuthProvider, "code"))
}

// TestNewRejectsAMalformedEncryptionKey covers the subkey derivation failing:
// the store refuses to open rather than running with no chain or code key.
func TestNewRejectsAMalformedEncryptionKey(t *testing.T) {
	t.Parallel()

	setupPostgresContainer(t)

	ctx := context.Background()
	name := fmt.Sprintf("dbbat_store_%d", testDBSeq.Add(1))

	_, err := testAdminDB.ExecContext(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)

	t.Cleanup(func() {
		_, _ = testAdminDB.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})

	_, err = New(ctx, testDatabaseDSN(name), Options{EncryptionKey: []byte("short")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to derive")
}
