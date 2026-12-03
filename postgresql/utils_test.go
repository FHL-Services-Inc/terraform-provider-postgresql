package postgresql

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/lib/pq"
)

const (
	dbNamePrefix     = "tf_tests_db"
	roleNamePrefix   = "tf_tests_role"
	testRolePassword = "testpwd"
)

func closeDB(t *testing.T, db *sql.DB) {
	if err := db.Close(); err != nil {
		t.Fatalf("could not close connection to database: %v", err)
	}
}

// Can be used in a PreCheck function to disable test based on feature.
func testCheckCompatibleVersion(t *testing.T, feature featureName) {
	// Often the first connection of a test: it uses the environment as the
	// test left it, as the provider under test does (see testAccEnvClient).
	db, err := testAccEnvClient(t).Connect()
	if err != nil {
		t.Fatalf("could connect to database: %v", err)
	}
	if !db.featureSupported(feature) {
		t.Skipf("Skip extension tests for Postgres %s", db.version)
	}
}

// Some tests have to be run as a real superuser (not RDS like)
func testSuperuserPreCheck(t *testing.T) {
	client := testAccProvider.Meta().(*Client)
	if !client.config.Superuser {
		t.Skip("Skip test: This test can be run only with a real superuser")
	}
}

func getTestConfig(t *testing.T) Config {
	getEnv := func(key, fallback string) string {
		value := os.Getenv(key)
		if len(value) == 0 {
			return fallback
		}
		return value
	}

	dbPort, err := strconv.Atoi(getEnv("PGPORT", "5432"))
	if err != nil {
		t.Fatalf("could not cast PGPORT value as integer: %v", err)
	}

	return Config{
		Scheme:   "postgres",
		Host:     getEnv("PGHOST", "localhost"),
		Port:     dbPort,
		Username: getEnv("PGUSER", ""),
		Password: getEnv("PGPASSWORD", ""),
		SSLMode:  getEnv("PGSSLMODE", ""),
	}
}

func skipIfNotAcc(t *testing.T) {
	if os.Getenv(resource.EnvTfAcc) == "" {
		t.Skipf("Acceptance tests skipped unless env '%s' set", resource.EnvTfAcc)
	}
}

// Skip tests on RDS like environments
func skipIfNotSuperuser(t *testing.T) {
	if os.Getenv("PGSUPERUSER") == "false" {
		t.Skip("Acceptance tests skipped due to lack of real superuser privileges")
	}
}

// dbExecute is a test helper to create a pool, execute one query then close the pool
func dbExecute(t *testing.T, dsn, query string, args ...any) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("could to create connection pool: %v", err)
	}
	defer closeDB(t, db)

	// Create the test DB
	if _, err = db.Exec(query, args...); err != nil {
		t.Fatalf("could not execute query %s: %v", query, err)
	}
}

// dropTestDatabase drops dbName (if it exists) out-of-band, i.e. not through
// the provider. With max_idle_connections > 0 the provider under test may still
// hold idle connections to it, which a plain DROP DATABASE rejects with "being
// accessed by other users". Those sessions are terminated first, and the drop
// uses WITH (FORCE) on PostgreSQL 13+. Older servers retry while a backend
// sneaks in between the terminate and the drop.
//
// Only the sessions of roles whose privileges the current user has are
// terminated, which is what pg_terminate_backend allows: in the rds profile an
// autovacuum worker on the database (it has no role, so only a superuser can
// signal it) made pg_terminate_backend, and WITH (FORCE), fail with
// "permission denied to terminate process". A plain DROP DATABASE stops
// autovacuum workers itself and waits a few seconds for other sessions, so the
// drop falls back to it.
func dropTestDatabase(t *testing.T, config Config, dbName string) {
	t.Helper()

	db, err := sql.Open("postgres", config.connStr("postgres"))
	if err != nil {
		t.Fatalf("could not create connection pool: %v", err)
	}
	defer closeDB(t, db)

	var versionNum int
	if err := db.QueryRow("SELECT current_setting('server_version_num')::int").Scan(&versionNum); err != nil {
		t.Fatalf("could not read server version: %v", err)
	}
	drop := fmt.Sprintf("DROP DATABASE IF EXISTS %s", pq.QuoteIdentifier(dbName))
	if versionNum >= 130000 {
		drop += " WITH (FORCE)"
	}

	const attempts = 5
	for i := 1; ; i++ {
		if _, err := db.Exec(
			`SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			  WHERE datname = $1 AND pid <> pg_backend_pid() AND pg_has_role(usesysid, 'USAGE')`,
			dbName,
		); err != nil {
			t.Fatalf("could not terminate connections to database %s: %v", dbName, err)
		}
		_, err := db.Exec(drop)
		if err == nil {
			return
		}
		var pqErr *pq.Error
		if forced := " WITH (FORCE)"; errors.As(err, &pqErr) && pqErr.Code == "42501" && strings.HasSuffix(drop, forced) {
			drop = strings.TrimSuffix(drop, forced)
			continue
		}
		if i == attempts || !errors.As(err, &pqErr) || pqErr.Code != "55006" { // object_in_use
			t.Fatalf("could not drop database %s: %v", dbName, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func getTestDBNames(dbSuffix string) (dbName string, roleName string) {
	dbName = fmt.Sprintf("%s_%s", dbNamePrefix, dbSuffix)
	roleName = fmt.Sprintf("%s_%s", roleNamePrefix, dbSuffix)

	return
}

// setupTestDatabase creates all needed resources before executing a terraform test
// and provides the teardown function to delete all these resources.
func setupTestDatabase(t *testing.T, createDB, createRole bool) (string, func()) {
	config := getTestConfig(t)

	suffix := testUniqueSuffix()

	dbName, roleName := getTestDBNames(suffix)

	if createRole {
		dbExecute(t, config.connStr("postgres"), fmt.Sprintf(
			"CREATE ROLE %s LOGIN ENCRYPTED PASSWORD '%s'",
			roleName, testRolePassword,
		))
	}

	if createDB {
		dbExecute(t, config.connStr("postgres"), fmt.Sprintf("CREATE DATABASE %s", dbName))
		// Create a test schema in this new database and grant usage to rolName
		dbExecute(t, config.connStr(dbName), "CREATE SCHEMA test_schema")
		dbExecute(t, config.connStr(dbName), fmt.Sprintf("GRANT usage ON SCHEMA test_schema to %s", roleName))
		dbExecute(t, config.connStr(dbName), "CREATE SCHEMA dev_schema")
		dbExecute(t, config.connStr(dbName), fmt.Sprintf("GRANT usage ON SCHEMA dev_schema to %s", roleName))
	}

	return suffix, func() {
		dropTestDatabase(t, config, dbName)
		dbExecute(t, config.connStr("postgres"), fmt.Sprintf("DROP ROLE IF EXISTS %s", roleName))
	}
}

// createTestRole creates a role before executing a terraform test
// and provides the teardown function to delete all these resources.
func createTestRole(t *testing.T, roleName string) func() {
	config := getTestConfig(t)

	dbExecute(t, config.connStr("postgres"), fmt.Sprintf(
		"CREATE ROLE %s LOGIN ENCRYPTED PASSWORD '%s'",
		roleName, testRolePassword,
	))

	return func() {
		dbExecute(t, config.connStr("postgres"), fmt.Sprintf("DROP ROLE IF EXISTS %s", roleName))
	}
}

func createTestTables(t *testing.T, dbSuffix string, tables []string, owner string) func() {
	config := getTestConfig(t)
	dbName, _ := getTestDBNames(dbSuffix)
	adminUser := config.getDatabaseUsername()

	db, err := sql.Open("postgres", config.connStr(dbName))
	if err != nil {
		t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
	}
	defer closeDB(t, db)

	if owner != "" {
		if !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s", owner)); err != nil {
			t.Fatalf("could not set role to %s: %v", owner, err)
		}
	}

	for _, table := range tables {
		if _, err := db.Exec(fmt.Sprintf("CREATE TABLE %s (val text, test_column_one text, test_column_two text)", table)); err != nil {
			t.Fatalf("could not create test table in db %s: %v", dbName, err)
		}
		if owner != "" {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s OWNER TO %s", table, owner)); err != nil {
				t.Fatalf("could not set test_table owner to %s: %v", owner, err)
			}
		}
	}
	if owner != "" && !config.Superuser {
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
			t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
		}
	}

	// In this case we need to drop table after each test.
	return func() {
		db, err := sql.Open("postgres", config.connStr(dbName))
		if err != nil {
			t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
		}
		defer closeDB(t, db)

		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}

		for _, table := range tables {
			if _, err := db.Exec(fmt.Sprintf("DROP TABLE %s", table)); err != nil {
				t.Fatalf("could not drop table %s: %v", table, err)
			}
		}
		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
				t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
			}
		}

	}
}

func createTestSchemas(t *testing.T, dbSuffix string, schemas []string, owner string) func() {
	config := getTestConfig(t)
	dbName, _ := getTestDBNames(dbSuffix)
	adminUser := config.getDatabaseUsername()

	db, err := sql.Open("postgres", config.connStr(dbName))
	if err != nil {
		t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
	}
	defer closeDB(t, db)

	if owner != "" {
		if !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s", owner)); err != nil {
			t.Fatalf("could not set role to %s: %v", owner, err)
		}
	}

	for _, schema := range schemas {
		if _, err := db.Exec(fmt.Sprintf("CREATE SCHEMA %s", schema)); err != nil {
			t.Fatalf("could not create test schema in db %s: %v", dbName, err)
		}
		if owner != "" {
			if _, err := db.Exec(fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s", schema, owner)); err != nil {
				t.Fatalf("could not set test schema owner to %s: %v", owner, err)
			}
		}
	}
	if owner != "" && !config.Superuser {
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
			t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
		}
	}

	// In this case we need to drop schema after each test.
	return func() {
		db, err := sql.Open("postgres", config.connStr(dbName))
		if err != nil {
			t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
		}
		defer closeDB(t, db)

		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}

		for _, schema := range schemas {
			if _, err := db.Exec(fmt.Sprintf("DROP SCHEMA %s CASCADE", schema)); err != nil {
				t.Fatalf("could not drop schema %s: %v", schema, err)
			}
		}
		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
				t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
			}
		}
	}
}

func createTestSequences(t *testing.T, dbSuffix string, sequences []string, owner string) func() {
	config := getTestConfig(t)
	dbName, _ := getTestDBNames(dbSuffix)
	adminUser := config.getDatabaseUsername()

	db, err := sql.Open("postgres", config.connStr(dbName))
	if err != nil {
		t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
	}
	defer closeDB(t, db)

	if owner != "" {
		if !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s", owner)); err != nil {
			t.Fatalf("could not set role to %s: %v", owner, err)
		}
	}

	for _, sequence := range sequences {
		if _, err := db.Exec(fmt.Sprintf("CREATE sequence %s", sequence)); err != nil {
			t.Fatalf("could not create test sequence in db %s: %v", dbName, err)
		}
		if owner != "" {
			if _, err := db.Exec(fmt.Sprintf("ALTER sequence %s OWNER TO %s", sequence, owner)); err != nil {
				t.Fatalf("could not set test_sequence owner to %s: %v", owner, err)
			}
		}
	}
	if owner != "" && !config.Superuser {
		if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
			t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
		}
	}

	return func() {
		db, err := sql.Open("postgres", config.connStr(dbName))
		if err != nil {
			t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
		}
		defer closeDB(t, db)

		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("GRANT %s TO CURRENT_USER", owner)); err != nil {
				t.Fatalf("could not grant role %s to current user: %v", owner, err)
			}
		}

		for _, sequence := range sequences {
			if _, err := db.Exec(fmt.Sprintf("DROP sequence %s", sequence)); err != nil {
				t.Fatalf("could not drop table %s: %v", sequence, err)
			}
		}
		if owner != "" && !config.Superuser {
			if _, err := db.Exec(fmt.Sprintf("SET ROLE %s; REVOKE %s FROM %s", adminUser, owner, adminUser)); err != nil {
				t.Fatalf("could not revoke role %s from %s: %v", owner, adminUser, err)
			}
		}

	}
}

// testHasGrantForQuery executes a query and checks that it fails if
// we were not allowed or success if we're allowed.
func testHasGrantForQuery(db *sql.DB, query string, allowed bool) error {
	_, err := db.Exec(query)
	if err != nil {
		if allowed {
			return fmt.Errorf("could not execute %s as expected: %w", query, err)
		}
		return nil
	}

	if !allowed {
		return fmt.Errorf("did not fail as expected when executing query '%s'", query)
	}
	return nil
}

func connectAsTestRole(t *testing.T, role, dbName string) *sql.DB {
	config := getTestConfig(t)

	// Connect as the test role
	config.Username = role
	config.Password = testRolePassword

	db, err := sql.Open("postgres", config.connStr(dbName))
	if err != nil {
		t.Fatalf("could not open connection pool for db %s: %v", dbName, err)
	}
	return db
}

func testCheckTablesPrivileges(t *testing.T, dbName, roleName string, tables []string, allowedPrivileges []string) error {
	db := connectAsTestRole(t, roleName, dbName)
	defer closeDB(t, db)

	for _, table := range tables {
		queries := map[string]string{
			"SELECT": fmt.Sprintf("SELECT count(*) FROM %s", table),
			"INSERT": fmt.Sprintf("INSERT INTO %s VALUES ('test')", table),
			"UPDATE": fmt.Sprintf("UPDATE %s SET val = 'test'", table),
			"DELETE": fmt.Sprintf("DELETE FROM %s", table),
		}

		for queryType, query := range queries {
			if err := testHasGrantForQuery(db, query, sliceContainsStr(allowedPrivileges, queryType)); err != nil {
				return err
			}
		}
	}
	return nil
}

func testCheckSchemasPrivileges(t *testing.T, dbName, roleName string, schemas []string, allowedPrivileges []string) error {
	db := connectAsTestRole(t, roleName, dbName)
	defer closeDB(t, db)

	for _, schema := range schemas {
		queries := map[string]string{
			"USAGE":  fmt.Sprintf("DROP TABLE IF EXISTS %s.test_table", schema),
			"CREATE": fmt.Sprintf("CREATE TABLE %s.test_table()", schema),
		}

		for queryType, query := range queries {
			if err := testHasGrantForQuery(db, query, sliceContainsStr(allowedPrivileges, queryType)); err != nil {
				return err
			}
		}
	}
	return nil
}

func testCheckColumnPrivileges(t *testing.T, dbName, roleName string, tables []string, allowedPrivileges []string, columns []string) error {
	db := connectAsTestRole(t, roleName, dbName)
	defer closeDB(t, db)

	columnValues := []string{}
	for _, col := range columns {
		columnValues = append(columnValues, fmt.Sprint("'", col, "'"))
	}

	updateColumnValues := []string{}
	for i := range columns {
		updateColumnValues = append(updateColumnValues, fmt.Sprint(columns[i], " = ", columnValues[i]))
	}

	for _, table := range tables {
		queries := map[string]string{
			"SELECT": fmt.Sprintf("SELECT %s FROM %s", strings.Join(columns, ", "), table),
			"INSERT": fmt.Sprintf("INSERT INTO %s(%s) VALUES (%s)", table, strings.Join(columns, ", "), strings.Join(columnValues, ", ")),
			"UPDATE": fmt.Sprintf("UPDATE %s SET %s", table, strings.Join(updateColumnValues, ", ")),
		}

		for queryType, query := range queries {
			if err := testHasGrantForQuery(db, query, sliceContainsStr(allowedPrivileges, queryType)); err != nil {
				return err
			}
		}
	}
	return nil
}

// testCheckCanExecute skips the test if the connected user cannot execute the
// statements, which are rolled back. It is used by the tests which need privileges
// that depend on the environment (e.g.: the master user of a managed service is not
// a superuser but is allowed to do most of what a superuser does).
func testCheckCanExecute(t *testing.T, what string, statements ...string) {
	client := testAccProvider.Meta().(*Client)
	db, err := client.Connect()
	if err != nil {
		t.Fatalf("could not connect to database: %v", err)
	}

	txn, err := db.Begin()
	if err != nil {
		t.Fatalf("could not start transaction: %v", err)
	}
	defer func() {
		_ = txn.Rollback()
	}()

	for _, statement := range statements {
		if _, err := txn.Exec(statement); err != nil {
			t.Skipf("Skip test: the connected user cannot %s: %v", what, err)
		}
	}
}

// testCheckCanSetSecurityLabel skips the test if the dummy label provider is not
// loaded or if the connected user cannot set a label.
func testCheckCanSetSecurityLabel(t *testing.T) {
	testCheckCanExecute(
		t, "set a security label of the dummy provider",
		"CREATE ROLE tf_probe_label",
		"SECURITY LABEL FOR dummy ON ROLE tf_probe_label IS 'classified'",
	)
}

// dropTestDatabase must drop a database while a session it may not terminate
// is connected to it: an autovacuum worker in the rds profile in CI, here the
// session of another role. Not parallel: the drop waits for sessions, and
// parallel tests would slow it past the server's timeout.
func TestAccDropTestDatabaseWithForeignSession(t *testing.T) {
	skipIfNotAcc(t)

	config := getTestConfig(t)
	dbName, roleName := getTestDBNames(testUniqueSuffix())
	dbExecute(t, config.connStr("postgres"), fmt.Sprintf(
		"CREATE ROLE %s LOGIN PASSWORD '%s'", roleName, testRolePassword))
	defer dbExecute(t, config.connStr("postgres"), fmt.Sprintf("DROP ROLE IF EXISTS %s", roleName))
	dbExecute(t, config.connStr("postgres"), fmt.Sprintf("CREATE DATABASE %s", dbName))

	other := config
	other.Username = roleName
	other.Password = testRolePassword
	otherDB, err := sql.Open("postgres", other.connStr(dbName))
	if err != nil {
		t.Fatalf("could not create connection pool: %v", err)
	}
	defer closeDB(t, otherDB)
	// The session ends with the query instead of staying idle in the pool.
	otherDB.SetMaxIdleConns(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Ends after 2 s, or earlier with an error if it is terminated.
		_, _ = otherDB.Exec("SELECT pg_sleep(2)")
	}()

	db, err := sql.Open("postgres", config.connStr("postgres"))
	if err != nil {
		t.Fatalf("could not create connection pool: %v", err)
	}
	defer closeDB(t, db)
	for i := 0; ; i++ {
		var sessions int
		if err := db.QueryRow("SELECT count(*) FROM pg_stat_activity WHERE datname = $1", dbName).Scan(&sessions); err != nil {
			t.Fatalf("could not read sessions: %v", err)
		}
		if sessions > 0 {
			break
		}
		if i == 50 {
			t.Fatalf("the session of %s did not connect to %s", roleName, dbName)
		}
		time.Sleep(20 * time.Millisecond)
	}

	dropTestDatabase(t, config, dbName)
	<-done

	var exists bool
	if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", dbName).Scan(&exists); err != nil {
		t.Fatalf("could not check database %s: %v", dbName, err)
	}
	if exists {
		t.Errorf("database %s still exists", dbName)
	}
}
