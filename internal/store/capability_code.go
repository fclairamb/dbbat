package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// hashCapabilityCode is what the store writes as oauth_states.state for the
// rows that park a credential behind a one-time code: the device code of a
// device authorization (which unlocks a freshly minted API key) and the code
// of a login exchange (which unlocks a web session token). Storing the code
// itself would let anyone who can read the store redeem the credential the row
// encrypts, without ever needing DBB_KEY.
//
// Both codes are 32 random bytes, so a keyed SHA-256 is enough (no Argon2id,
// which would slow the 5-second device poll) and keeps the lookup a single
// indexed equality. The provider is mixed in so a code of one kind can never
// match a row of the other.
//
// codeKey is an HKDF subkey of DBB_KEY. A store opened without an encryption
// key (tests only: a serving process always has one) hashes under an empty
// HMAC key, which still keeps the code itself out of the row.
func (s *Store) hashCapabilityCode(provider, code string) string {
	mac := hmac.New(sha256.New, s.codeKey)
	mac.Write([]byte(provider))
	mac.Write([]byte{0})
	mac.Write([]byte(code))

	return hex.EncodeToString(mac.Sum(nil))
}
