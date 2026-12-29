package migrator

// ResetMigrations drops everything but the bootstrap migration from the global
// registry, so that registrations do not leak between tests.
func ResetMigrations() {
	migrations = migrations[:1:1]
}
