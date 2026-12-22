package cloud

import (
	"context"
	"os"
	"strings"
	"testing"
)

// requireDatabaseTestsEnv promotes unconfigured database tests from skips to
// hard failures. CI sets it so removing or misconfiguring the test database
// fails the regression step instead of letting the suite pass without running
// the PostgreSQL-backed tests.
const requireDatabaseTestsEnv = "MILEVIA_REQUIRE_DATABASE_TESTS"

func databaseTestsRequired() bool {
	return strings.TrimSpace(os.Getenv(requireDatabaseTestsEnv)) != ""
}

// testDatabaseURL returns the DSN from envName, or skips when database tests
// are not configured locally. In required mode a missing DSN is a hard failure.
func testDatabaseURL(t *testing.T, envName, purpose string) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(envName))
	if dsn == "" {
		if databaseTestsRequired() {
			t.Fatalf("%s is not set: %s; refusing to skip because %s is set", envName, purpose, requireDatabaseTestsEnv)
		}
		t.Skip("set " + envName + " to " + purpose)
	}
	return dsn
}

// TestMigrateTestDatabase applies the production schema migration to the
// configured test database. The mobile stream runtime tests deliberately build
// the Server without calling New (which runs the migration), so CI runs this
// test first to prepare the schema they depend on.
func TestMigrateTestDatabase(t *testing.T) {
	dsn := testDatabaseURL(t, "MILEVIA_TEST_DATABASE_URL", "prepare the test database schema")
	server, err := New(context.Background(), Config{
		DatabaseURL:     dsn,
		EnrollmentToken: "enroll-token",
		UserToken:       "user-token",
	})
	if err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	server.Close()
}
