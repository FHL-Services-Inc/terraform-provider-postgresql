package postgresql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	"github.com/lib/pq"
)

const (
	roleSettingRoleAttr      = "role"
	roleSettingDatabaseAttr  = "database"
	roleSettingParameterAttr = "parameter"
	roleSettingValueAttr     = "value"

	roleSettingIDSeparator = "|"
)

var roleSettingParameterRegexp = regexp.MustCompile(`^[a-z_][a-z0-9_$]*(\.[a-z_][a-z0-9_$]*)*$`)

var roleSettingListQuoteParameters = []string{
	"local_preload_libraries",
	roleSearchPathAttr,
	"session_preload_libraries",
	"shared_preload_libraries",
	"temp_tablespaces",
	"unix_socket_directories",
}

var roleSettingParametersManagedByRole = []string{
	roleSearchPathAttr,
	roleStatementTimeoutAttr,
	roleIdleInTransactionSessionTimeoutAttr,
	"role",
}

func resourcePostgreSQLRoleSetting() *schema.Resource {
	return &schema.Resource{
		Create: PGResourceFunc(resourcePostgreSQLRoleSettingCreate),
		Read:   PGResourceFunc(resourcePostgreSQLRoleSettingRead),
		Update: PGResourceFunc(resourcePostgreSQLRoleSettingUpdate),
		Delete: PGResourceFunc(resourcePostgreSQLRoleSettingDelete),
		Importer: &schema.ResourceImporter{
			StateContext: resourcePostgreSQLRoleSettingImport,
		},
		CustomizeDiff: resourcePostgreSQLRoleSettingCustomizeDiff,

		Schema: map[string]*schema.Schema{
			roleSettingRoleAttr: {
				Type:         schema.TypeString,
				Required:     true,
				ForceNew:     true,
				ValidateFunc: validation.StringIsNotEmpty,
				Description:  "The name of the existing role the setting applies to",
			},
			roleSettingDatabaseAttr: {
				Type:         schema.TypeString,
				Optional:     true,
				ForceNew:     true,
				ValidateFunc: validation.StringIsNotEmpty,
				Description:  "The database the setting applies to (ALTER ROLE ... IN DATABASE). If unset, the setting applies to the role in every database",
			},
			roleSettingParameterAttr: {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
				ValidateFunc: validation.StringMatch(
					roleSettingParameterRegexp,
					"must be a lower case configuration parameter name, e.g. work_mem or pgaudit.log",
				),
				Description: "The name of the configuration parameter, e.g. work_mem or pgaudit.log",
			},
			roleSettingValueAttr: {
				Type:         schema.TypeString,
				Required:     true,
				ValidateFunc: validation.StringIsNotEmpty,
				Description:  "The value of the parameter, as it is stored by PostgreSQL",
			},
		},
	}
}

func resourcePostgreSQLRoleSettingCustomizeDiff(_ context.Context, d *schema.ResourceDiff, _ any) error {
	if !d.NewValueKnown(roleSettingParameterAttr) {
		return nil
	}
	parameter := d.Get(roleSettingParameterAttr).(string)
	if slices.Contains(roleSettingListQuoteParameters, parameter) {
		return fmt.Errorf(
			"%s is not supported: PostgreSQL quotes the elements of this list parameter, so the stored value would differ from the configured one",
			parameter,
		)
	}
	if !d.NewValueKnown(roleSettingDatabaseAttr) || d.Get(roleSettingDatabaseAttr).(string) != "" {
		return nil
	}
	if slices.Contains(roleSettingParametersManagedByRole, parameter) {
		return fmt.Errorf(
			"%s is managed by the postgresql_role resource for the whole role; set it there, or set database to scope it to one database",
			parameter,
		)
	}
	return nil
}

func resourcePostgreSQLRoleSettingImport(_ context.Context, d *schema.ResourceData, _ any) ([]*schema.ResourceData, error) {
	role, database, parameter, err := parseRoleSettingID(d.Id())
	if err != nil {
		return nil, err
	}
	d.Set(roleSettingRoleAttr, role)
	if database != "" {
		d.Set(roleSettingDatabaseAttr, database)
	}
	d.Set(roleSettingParameterAttr, parameter)
	d.SetId(roleSettingID(role, database, parameter))

	return []*schema.ResourceData{d}, nil
}

func roleSettingID(role, database, parameter string) string {
	return strings.Join([]string{role, database, parameter}, roleSettingIDSeparator)
}

func parseRoleSettingID(id string) (role, database, parameter string, err error) {
	rest, parameter, ok := cutLast(id, roleSettingIDSeparator)
	if ok {
		role, database, ok = strings.Cut(rest, roleSettingIDSeparator)
	}
	if !ok || role == "" || !roleSettingParameterRegexp.MatchString(parameter) {
		return "", "", "", fmt.Errorf(
			"invalid role setting ID %q, expected <role>|<database>|<parameter> with an empty database for a setting of the whole role, e.g. app_user||work_mem",
			id,
		)
	}
	return role, database, parameter, nil
}

func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func resourcePostgreSQLRoleSettingCreate(db *DBConnection, d *schema.ResourceData) error {
	role, database, parameter := roleSettingKey(d)

	if err := setRoleSetting(db, role, database, parameter, d.Get(roleSettingValueAttr).(string)); err != nil {
		return err
	}

	d.SetId(roleSettingID(role, database, parameter))

	return resourcePostgreSQLRoleSettingRead(db, d)
}

func resourcePostgreSQLRoleSettingRead(db *DBConnection, d *schema.ResourceData) error {
	role, database, parameter := roleSettingKey(d)

	var setting string
	err := db.QueryRow(
		`SELECT s
		FROM pg_catalog.pg_db_role_setting drs
		JOIN pg_catalog.pg_roles r ON r.oid = drs.setrole
		LEFT JOIN pg_catalog.pg_database db ON db.oid = drs.setdatabase
		CROSS JOIN LATERAL unnest(drs.setconfig) s
		WHERE r.rolname = $1
		  AND ((drs.setdatabase = 0 AND $2 = '') OR db.datname = $2)
		  AND lower(split_part(s, '=', 1)) = $3`,
		role, database, parameter,
	).Scan(&setting)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		log.Printf("[WARN] PostgreSQL setting %s of role %s (database %q) not found, removing it from state", parameter, role, database)
		d.SetId("")
		return nil
	case err != nil:
		return fmt.Errorf("error reading setting %s of role %s: %w", parameter, role, err)
	}

	d.Set(roleSettingValueAttr, roleSettingValue(setting))

	return nil
}

func roleSettingValue(setting string) string {
	_, value, _ := strings.Cut(setting, "=")
	return value
}

func resourcePostgreSQLRoleSettingUpdate(db *DBConnection, d *schema.ResourceData) error {
	if d.HasChange(roleSettingValueAttr) {
		role, database, parameter := roleSettingKey(d)
		if err := setRoleSetting(db, role, database, parameter, d.Get(roleSettingValueAttr).(string)); err != nil {
			return err
		}
	}

	return resourcePostgreSQLRoleSettingRead(db, d)
}

func resourcePostgreSQLRoleSettingDelete(db *DBConnection, d *schema.ResourceData) error {
	role, database, parameter := roleSettingKey(d)

	txn, err := startTransaction(db.client, "")
	if err != nil {
		return err
	}
	defer deferredRollback(txn)

	exists, err := roleExists(txn, role)
	if err != nil {
		return err
	}
	if exists && database != "" {
		err = txn.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = $1)", database).Scan(&exists)
		if err != nil {
			return fmt.Errorf("could not check if database %s exists: %w", database, err)
		}
	}
	if !exists {
		d.SetId("")
		return nil
	}

	if err := pgLockRole(txn, role); err != nil {
		return err
	}

	query := fmt.Sprintf("ALTER ROLE %s%s RESET %s", pq.QuoteIdentifier(role), roleSettingInDatabase(database), pq.QuoteIdentifier(parameter))
	if _, err := txn.Exec(query); err != nil {
		return fmt.Errorf("could not reset %s for role %s: %w", parameter, role, err)
	}

	if err := txn.Commit(); err != nil {
		return fmt.Errorf("could not commit transaction: %w", err)
	}

	d.SetId("")

	return nil
}

func roleSettingKey(d *schema.ResourceData) (role, database, parameter string) {
	return d.Get(roleSettingRoleAttr).(string), d.Get(roleSettingDatabaseAttr).(string), d.Get(roleSettingParameterAttr).(string)
}

func roleSettingInDatabase(database string) string {
	if database == "" {
		return ""
	}
	return " IN DATABASE " + pq.QuoteIdentifier(database)
}

func setRoleSetting(db *DBConnection, role, database, parameter, value string) error {
	txn, err := startTransaction(db.client, "")
	if err != nil {
		return err
	}
	defer deferredRollback(txn)

	if err := pgLockRole(txn, role); err != nil {
		return err
	}

	query := fmt.Sprintf(
		"ALTER ROLE %s%s SET %s TO %s",
		pq.QuoteIdentifier(role), roleSettingInDatabase(database), pq.QuoteIdentifier(parameter), pq.QuoteLiteral(value),
	)
	if _, err := txn.Exec(query); err != nil {
		return fmt.Errorf("could not set %s for role %s: %w", parameter, role, err)
	}

	if err := txn.Commit(); err != nil {
		return fmt.Errorf("could not commit transaction: %w", err)
	}

	return nil
}
