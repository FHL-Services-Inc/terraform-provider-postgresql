package postgresql

import (
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/lib/pq"
)

func TestValidateExcludedObjects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  map[string]any
		wantErr string
	}{
		{
			name:   "nothing excluded from a schema grant",
			values: map[string]any{"object_type": "schema"},
		},
		{
			name:   "excluded tables",
			values: map[string]any{"object_type": "table", "excluded_objects": []any{"t1", "odd(name)"}},
		},
		{
			name:   "excluded routine name",
			values: map[string]any{"object_type": "routine", "excluded_objects": []any{"f"}},
		},
		{
			name:    "listed and excluded objects",
			values:  map[string]any{"object_type": "table", "objects": []any{"t1"}, "excluded_objects": []any{"t2"}},
			wantErr: "cannot specify both `objects` and `excluded_objects`",
		},
		{
			name:    "schema grant",
			values:  map[string]any{"object_type": "schema", "excluded_objects": []any{"t1"}},
			wantErr: "cannot specify `excluded_objects` when `object_type` is `schema`",
		},
		{
			name:    "column grant",
			values:  map[string]any{"object_type": "column", "excluded_objects": []any{"t1"}},
			wantErr: "cannot specify `excluded_objects` when `object_type` is `column`",
		},
		{
			name:    "routine signature",
			values:  map[string]any{"object_type": "function", "excluded_objects": []any{"f(integer)"}},
			wantErr: "without an argument list",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateExcludedObjects(grantResourceData(t, tc.values))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestGrantExcludedObjectsReplacement: adding exclusions replaces the grant,
// removing them updates it in place.
func TestGrantExcludedObjectsReplacement(t *testing.T) {
	r := resourcePostgreSQLGrant()
	attrs := func(excluded ...any) map[string]any {
		return map[string]any{
			"role": "r", "database": "db", "schema": "s", "object_type": "table",
			"excluded_objects": excluded, "privileges": []any{"SELECT"}, "with_grant_option": false,
		}
	}

	for _, tc := range []struct {
		name          string
		before, after []any
		replace       bool
	}{
		{"first exclusion", nil, []any{"a"}, true},
		{"one more", []any{"a"}, []any{"a", "b"}, true},
		{"one for another", []any{"a"}, []any{"b"}, true},
		{"one less", []any{"a", "b"}, []any{"a"}, false},
		{"none left", []any{"a"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := grantResourceData(t, attrs(tc.before...))
			d.SetId("some-id")
			diff, err := r.SimpleDiff(t.Context(), d.State(), terraform.NewResourceConfigRaw(attrs(tc.after...)), nil)
			if err != nil {
				t.Fatal(err)
			}
			if diff.Empty() {
				t.Fatal("no diff")
			}
			if got := diff.RequiresNew(); got != tc.replace {
				t.Fatalf("RequiresNew = %v, want %v: %v", got, tc.replace, diff)
			}
		})
	}
}

// TestAccPostgresqlGrant_ExcludedTables: excluded tables are neither granted,
// revoked nor read (the plan after each apply must be empty although their
// privileges differ). Excluding a table revokes the role's privileges on it,
// even when the apply fails halfway and is run again; its owner owns no other
// table of the schema. A table no longer excluded loses its other privileges.
func TestAccPostgresqlGrant_ExcludedTables(t *testing.T) {
	t.Parallel()
	skipIfNotAcc(t)

	owner := testUniqueName("tf_tests_excluded_owner")
	dropOwner := createTestRole(t, owner)
	defer dropOwner()

	dbSuffix, teardown := setupTestDatabase(t, true, true)
	defer teardown()
	dbName, role := getTestDBNames(dbSuffix)
	config := getTestConfig(t)
	dsn := config.connStr(dbName)
	suDSN := testFixtureSuperuserDSN(t, dbName)

	for _, q := range []string{
		"CREATE TABLE test_schema.a (val int)",
		"CREATE TABLE test_schema.b (val int)",
		"CREATE TABLE test_schema.c (val int)",
		"CREATE VIEW test_schema.v AS SELECT 1 AS val",
		fmt.Sprintf("GRANT INSERT ON test_schema.a, test_schema.b TO %s", pq.QuoteIdentifier(role)),
	} {
		dbExecute(t, dsn, q)
	}
	dbExecute(t, suDSN, fmt.Sprintf("ALTER TABLE test_schema.c OWNER TO %s", pq.QuoteIdentifier(owner)))
	testMissingExcludedObjects(t, dsn, "table", []string{"a", "missing"}, []string{"missing"})

	tfConfig := func(excluded, privilege string) string {
		return fmt.Sprintf(`
resource "postgresql_grant" "test" {
  database         = %q
  role             = %q
  schema           = "test_schema"
  object_type      = "table"
  excluded_objects = %s
  privileges       = [%q]
}
`, dbName, role, excluded, privilege)
	}
	has := func(table, privilege string, want bool) resource.TestCheckFunc {
		return testCheckTablePrivilege(t, suDSN, role, "test_schema."+table, privilege, want)
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featurePrivileges)
		},
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: tfConfig(`["a", "b", "missing"]`, "SELECT"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("postgresql_grant.test", "excluded_objects.#", "3"),
					has("a", "SELECT", false), has("a", "INSERT", true),
					has("b", "SELECT", false), has("b", "INSERT", true),
					has("c", "SELECT", true),
					has("v", "SELECT", true),
				),
			},
			{
				Config:      tfConfig(`["b", "c"]`, "EXECUTE"),
				ExpectError: regexp.MustCompile("is not an allowed privilege"),
			},
			{
				Config: tfConfig(`["b", "c"]`, "SELECT"),
				Check: resource.ComposeTestCheckFunc(
					has("a", "SELECT", true), has("a", "INSERT", false),
					has("b", "SELECT", false), has("b", "INSERT", true),
					has("c", "SELECT", false),
					has("v", "SELECT", true),
				),
			},
			{
				Config: tfConfig(`["b"]`, "SELECT"),
				Check: resource.ComposeTestCheckFunc(
					has("a", "SELECT", true),
					has("b", "SELECT", false), has("b", "INSERT", true),
					has("c", "SELECT", true),
				),
			},
			{
				Config:  tfConfig(`["b"]`, "SELECT"),
				Destroy: true,
				Check: resource.ComposeTestCheckFunc(
					has("a", "SELECT", false),
					has("b", "INSERT", true),
					has("c", "SELECT", false),
					has("v", "SELECT", false),
				),
			},
		},
	})
}

func testMissingExcludedObjects(t *testing.T, dsn, objectType string, excluded, want []string) {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("could not create connection pool: %v", err)
	}
	defer closeDB(t, db)
	got, err := missingExcludedObjects(db, "test_schema", objectType, excluded)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("missing excluded objects = %q, want %q", got, want)
	}
}

// TestAccPostgresqlGrant_ExcludedFunctions: an excluded name leaves out every
// overload of the function.
func TestAccPostgresqlGrant_ExcludedFunctions(t *testing.T) {
	t.Parallel()
	skipIfNotAcc(t)

	dbSuffix, teardown := setupTestDatabase(t, true, true)
	defer teardown()
	dbName, role := getTestDBNames(dbSuffix)
	config := getTestConfig(t)
	dsn := config.connStr(dbName)

	for _, q := range []string{
		"CREATE FUNCTION test_schema.f(integer) RETURNS integer LANGUAGE sql AS 'SELECT 1'",
		"CREATE FUNCTION test_schema.f(text) RETURNS integer LANGUAGE sql AS 'SELECT 1'",
		"CREATE FUNCTION test_schema.g(integer) RETURNS integer LANGUAGE sql AS 'SELECT 1'",
	} {
		dbExecute(t, dsn, q)
	}
	testMissingExcludedObjects(t, dsn, "function", []string{"f", "missing"}, []string{"missing"})

	// PUBLIC can execute functions by default: look for the role's own entry.
	granted := func(function string, want bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			got := testQueryBool(t, dsn, `SELECT EXISTS (
  SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
  WHERE p.oid = $1::regprocedure AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $2))`,
				"test_schema."+function, role)
			if got != want {
				return fmt.Errorf("EXECUTE on %s granted to %s = %v, want %v", function, role, got, want)
			}
			return nil
		}
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featurePrivileges)
		},
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "postgresql_grant" "test" {
  database         = %q
  role             = %q
  schema           = "test_schema"
  object_type      = "function"
  excluded_objects = ["f"]
  privileges       = ["EXECUTE"]
}
`, dbName, role),
				Check: resource.ComposeTestCheckFunc(
					granted("f(integer)", false),
					granted("f(text)", false),
					granted("g(integer)", true),
				),
			},
		},
	})
}
