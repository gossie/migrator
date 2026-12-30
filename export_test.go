package migrator

// ResetMigrations empties the global registry, so that registrations do not leak
// between tests.
func ResetMigrations() {
	migrations = nil
}
