package postgresql

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/blang/semver"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/lib/pq"
)

func TestParseRoleSettingID(t *testing.T) {
	tests := []struct {
		id                        string
		role, database, parameter string
		wantErr                   bool
	}{
		{id: "app||work_mem", role: "app", parameter: "work_mem"},
		{id: "app|appdb|work_mem", role: "app", database: "appdb", parameter: "work_mem"},
		{id: "app||pgaudit.log", role: "app", parameter: "pgaudit.log"},
		{id: "app||app.settings.jwt_secret", role: "app", parameter: "app.settings.jwt_secret"},
		{id: "app|my|db|work_mem", role: "app", database: "my|db", parameter: "work_mem"},
		{id: "app", wantErr: true},
		{id: "app|work_mem", wantErr: true},
		{id: "|db|work_mem", wantErr: true},
		{id: "app||Work_Mem", wantErr: true},
		{id: "app||app..user", wantErr: true},
		{id: "app||app.", wantErr: true},
		{id: "app||", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			role, database, parameter, err := parseRoleSettingID(tt.id)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseRoleSettingID(%q) = %q, %q, %q, want error", tt.id, role, database, parameter)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRoleSettingID(%q) error: %v", tt.id, err)
			}
			if role != tt.role || database != tt.database || parameter != tt.parameter {
				t.Errorf("parseRoleSettingID(%q) = %q, %q, %q, want %q, %q, %q", tt.id, role, database, parameter, tt.role, tt.database, tt.parameter)
			}
			if got := roleSettingID(role, database, parameter); got != tt.id {
				t.Errorf("roleSettingID() = %q, want %q", got, tt.id)
			}
		})
	}
}

func TestRoleSettingValue(t *testing.T) {
	tests := map[string]string{
		"work_mem=4MB":            "4MB",
		"pgaudit.log=read, write": "read, write",
		"DateStyle=ISO, DMY":      "ISO, DMY",
		"application_name=a=b":    "a=b",
	}
	for setting, want := range tests {
		if got := roleSettingValue(setting); got != want {
			t.Errorf("roleSettingValue(%q) = %q, want %q", setting, got, want)
		}
	}
}

func TestAccPostgresqlRoleSetting_Basic(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_test")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingConfig(role, "4MB"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
					testAccCheckRoleSettingValue(role, "", "statement_timeout", "1000"),
					resource.TestCheckResourceAttr("postgresql_role_setting.test", "id", role+"||work_mem"),
					resource.TestCheckResourceAttr("postgresql_role_setting.test", "value", "4MB"),
				),
			},
			{
				Config: testAccPostgresqlRoleSettingConfig(role, "8MB"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "work_mem", "8MB"),
					testAccCheckRoleSettingValue(role, "", "statement_timeout", "1000"),
				),
			},
			{
				ResourceName:      "postgresql_role_setting.test",
				ImportState:       true,
				ImportStateId:     role + "||work_mem",
				ImportStateVerify: true,
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_InDatabase(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_db")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingInDatabaseConfig(role),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
					testAccCheckRoleSettingValue(role, "postgres", "work_mem", "16MB"),
					testAccCheckRoleSettingValue(role, "postgres", "statement_timeout", "5s"),
					resource.TestCheckResourceAttr("postgresql_role_setting.in_db", "id", role+"|postgres|work_mem"),
				),
			},
			{
				ResourceName:      "postgresql_role_setting.in_db",
				ImportState:       true,
				ImportStateId:     role + "|postgres|work_mem",
				ImportStateVerify: true,
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_SeveralSettingsOnOneRole(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_several")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingSeveralConfig(role),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
					testAccCheckRoleSettingValue(role, "", "maintenance_work_mem", "64MB"),
					testAccCheckRoleSettingValue(role, "", "datestyle", "ISO, DMY"),
					testAccCheckRoleSettingValue(role, "", "lock_timeout", "5s"),
					testAccCheckRoleSettingValue(role, "", "statement_timeout", "1000"),
				),
			},
			{
				Config:   testAccPostgresqlRoleSettingSeveralConfig(role),
				PlanOnly: true,
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_DriftIsRestored(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_drift")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingConfig(role, "4MB"),
				Check:  testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
			},
			{
				PreConfig: func() {
					testAccRoleSettingExec(t, fmt.Sprintf("ALTER ROLE %s RESET work_mem", pq.QuoteIdentifier(role)))
				},
				Config: testAccPostgresqlRoleSettingConfig(role, "4MB"),
				Check:  testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
			},
			{
				PreConfig: func() {
					testAccRoleSettingExec(t, fmt.Sprintf("ALTER ROLE %s SET work_mem TO '2MB'", pq.QuoteIdentifier(role)))
				},
				Config: testAccPostgresqlRoleSettingConfig(role, "4MB"),
				Check:  testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_RoleDroppedOutsideTerraform(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_external")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					testAccCreateExternalRole(t, role)
				},
				Config: testAccPostgresqlRoleSettingExternalConfig(role),
				Check:  testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
			},
			{
				PreConfig: func() {
					testAccRoleSettingExec(t, fmt.Sprintf("DROP ROLE %s", pq.QuoteIdentifier(role)))
				},
				Config:             testAccPostgresqlRoleSettingExternalConfig(role),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_DestroyResetsOnlyItsSetting(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_kept")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		CheckDestroy: resource.ComposeTestCheckFunc(
			testAccCheckPostgresqlRoleExists(role, nil, nil),
			testAccCheckRoleSettingValue(role, "", "work_mem", ""),
			testAccCheckRoleSettingValue(role, "", "statement_timeout", "1000"),
		),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					testAccCreateExternalRole(t, role)
					testAccRoleSettingExec(t, fmt.Sprintf("ALTER ROLE %s SET statement_timeout TO 1000", pq.QuoteIdentifier(role)))
				},
				Config: testAccPostgresqlRoleSettingExternalConfig(role),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "work_mem", "4MB"),
					testAccCheckRoleSettingValue(role, "", "statement_timeout", "1000"),
				),
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_ParameterManagedByRole(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_any")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccPostgresqlRoleSettingParameterConfig(role, "", "statement_timeout", "1000"),
				ExpectError: regexp.MustCompile(`statement_timeout is managed by the postgresql_role resource`),
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_ListQuoteParameterRejected(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_list")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccPostgresqlRoleSettingParameterConfig(role, "", "search_path", "app, public"),
				ExpectError: regexp.MustCompile(`search_path is not supported`),
			},
			{
				Config:      testAccPostgresqlRoleSettingParameterConfig(role, "postgres", "search_path", "app"),
				ExpectError: regexp.MustCompile(`search_path is not supported`),
			},
			{
				Config:      testAccPostgresqlRoleSettingParameterConfig(role, "postgres", "temp_tablespaces", "pg_default"),
				ExpectError: regexp.MustCompile(`temp_tablespaces is not supported`),
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_ImportMissingSetting(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_missing")
	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingRoleOnlyConfig(role),
			},
			{
				Config:        testAccPostgresqlRoleSettingRoleOnlyConfig(role) + testAccPostgresqlRoleSettingExternalConfig(role),
				ResourceName:  "postgresql_role_setting.external",
				ImportState:   true,
				ImportStateId: role + "||work_mem",
				ExpectError:   regexp.MustCompile(`Cannot import non-existent remote object`),
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_CustomParameterNames(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_custom")
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testSuperuserPreCheck(t)
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingCustomConfig(role),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckRoleSettingValue(role, "", "app.settings.jwt_secret", "s3cr3t"),
					testAccCheckRoleSettingValue(role, "", "app.user", "alice"),
					resource.TestCheckResourceAttr("postgresql_role_setting.jwt_secret", "id", role+"||app.settings.jwt_secret"),
				),
			},
			{
				Config:   testAccPostgresqlRoleSettingCustomConfig(role),
				PlanOnly: true,
			},
			{
				ResourceName:      "postgresql_role_setting.jwt_secret",
				ImportState:       true,
				ImportStateId:     role + "||app.settings.jwt_secret",
				ImportStateVerify: true,
			},
		},
	})
}

func TestAccPostgresqlRoleSetting_PgauditLog(t *testing.T) {
	t.Parallel()
	role := testUniqueName("role_setting_audit")
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testAccRoleSettingPgauditPreCheck(t)
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlRoleSettingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlRoleSettingParameterConfig(role, "", "pgaudit.log", "all"),
				Check:  testAccCheckRoleSettingValue(role, "", "pgaudit.log", "all"),
			},
			{
				Config: testAccPostgresqlRoleSettingParameterConfig(role, "", "pgaudit.log", "read, write"),
				Check:  testAccCheckRoleSettingValue(role, "", "pgaudit.log", "read, write"),
			},
		},
	})
}

func testAccRoleSettingPgauditPreCheck(t *testing.T) {
	client := testAccProvider.Meta().(*Client)
	if client.config.Superuser {
		return
	}
	db, err := client.Connect()
	if err != nil {
		t.Fatalf("could not connect to database: %v", err)
	}
	if db.version.LT(semver.MustParse("15.0.0")) {
		t.Skipf("Skip test: a non-superuser can set pgaudit.log only with GRANT SET ON PARAMETER, PostgreSQL 15+ (got %s)", db.version)
	}
}

func testAccRoleSettingExec(t *testing.T, query string) {
	t.Helper()
	config := getTestConfig(t)
	dbExecute(t, config.connStr("postgres"), query)
}

func testAccCreateExternalRole(t *testing.T, role string) {
	t.Helper()
	testAccRoleSettingExec(t, fmt.Sprintf("CREATE ROLE %s", pq.QuoteIdentifier(role)))
	t.Cleanup(func() {
		testAccRoleSettingExec(t, fmt.Sprintf("DROP ROLE IF EXISTS %s", pq.QuoteIdentifier(role)))
	})
}

func testAccCheckRoleSettingValue(role, database, parameter, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		got, err := readTestRoleSetting(role, database, parameter)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("%s for role %s (database %q) = %q, want %q", parameter, role, database, got, want)
		}
		return nil
	}
}

func readTestRoleSetting(role, database, parameter string) (string, error) {
	client := testAccProvider.Meta().(*Client)
	db, err := client.Connect()
	if err != nil {
		return "", err
	}

	var setting string
	err = db.QueryRow(
		`SELECT s
		FROM pg_catalog.pg_db_role_setting drs
		JOIN pg_catalog.pg_roles r ON r.oid = drs.setrole
		LEFT JOIN pg_catalog.pg_database d ON d.oid = drs.setdatabase
		CROSS JOIN LATERAL unnest(drs.setconfig) s
		WHERE r.rolname = $1
		  AND ((drs.setdatabase = 0 AND $2 = '') OR d.datname = $2)
		  AND lower(split_part(s, '=', 1)) = $3`,
		role, database, parameter,
	).Scan(&setting)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("could not read %s for role %s: %w", parameter, role, err)
	}
	return roleSettingValue(setting), nil
}

func testAccCheckPostgresqlRoleSettingDestroy(s *terraform.State) error {
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "postgresql_role_setting" {
			continue
		}

		role, database, parameter, err := parseRoleSettingID(rs.Primary.ID)
		if err != nil {
			return err
		}
		got, err := readTestRoleSetting(role, database, parameter)
		if err != nil {
			return err
		}
		if got != "" {
			return fmt.Errorf("%s for role %s (database %q) still set to %q after destroy", parameter, role, database, got)
		}
	}
	return nil
}

func testAccPostgresqlRoleSettingConfig(role, value string) string {
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name              = %q
  statement_timeout = 1000
}

resource "postgresql_role_setting" "test" {
  role      = postgresql_role.test.name
  parameter = "work_mem"
  value     = %q
}
`, role, value)
}

func testAccPostgresqlRoleSettingInDatabaseConfig(role string) string {
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name = %q
}

resource "postgresql_role_setting" "role_wide" {
  role      = postgresql_role.test.name
  parameter = "work_mem"
  value     = "4MB"
}

resource "postgresql_role_setting" "in_db" {
  role      = postgresql_role.test.name
  database  = "postgres"
  parameter = "work_mem"
  value     = "16MB"
}

resource "postgresql_role_setting" "statement_timeout_in_db" {
  role      = postgresql_role.test.name
  database  = "postgres"
  parameter = "statement_timeout"
  value     = "5s"
}
`, role)
}

func testAccPostgresqlRoleSettingSeveralConfig(role string) string {
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name              = %q
  statement_timeout = 1000
}

resource "postgresql_role_setting" "work_mem" {
  role      = postgresql_role.test.name
  parameter = "work_mem"
  value     = "4MB"
}

resource "postgresql_role_setting" "maintenance_work_mem" {
  role      = postgresql_role.test.name
  parameter = "maintenance_work_mem"
  value     = "64MB"
}

resource "postgresql_role_setting" "datestyle" {
  role      = postgresql_role.test.name
  parameter = "datestyle"
  value     = "ISO, DMY"
}

resource "postgresql_role_setting" "lock_timeout" {
  role      = postgresql_role.test.name
  parameter = "lock_timeout"
  value     = "5s"
}
`, role)
}

func testAccPostgresqlRoleSettingExternalConfig(role string) string {
	return fmt.Sprintf(`
resource "postgresql_role_setting" "external" {
  role      = %q
  parameter = "work_mem"
  value     = "4MB"
}
`, role)
}

func testAccPostgresqlRoleSettingParameterConfig(role, database, parameter, value string) string {
	databaseLine := ""
	if database != "" {
		databaseLine = fmt.Sprintf("  database  = %q\n", database)
	}
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name = %q
}

resource "postgresql_role_setting" "test" {
  role      = postgresql_role.test.name
%s  parameter = %q
  value     = %q
}
`, role, databaseLine, parameter, value)
}

func testAccPostgresqlRoleSettingRoleOnlyConfig(role string) string {
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name = %q
}
`, role)
}

func testAccPostgresqlRoleSettingCustomConfig(role string) string {
	return fmt.Sprintf(`
resource "postgresql_role" "test" {
  name = %q
}

resource "postgresql_role_setting" "jwt_secret" {
  role      = postgresql_role.test.name
  parameter = "app.settings.jwt_secret"
  value     = "s3cr3t"
}

resource "postgresql_role_setting" "user" {
  role      = postgresql_role.test.name
  parameter = "app.user"
  value     = "alice"
}
`, role)
}
