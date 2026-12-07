package store

// Exported for the external store_test package, which needs a real store and
// imports internal/usage (a package that itself imports store, so its tests
// cannot live in package store).
var (
	SetupTestStore    = setupTestStore
	TestEncryptionKey = testEncryptionKey
)
