package postgresql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/lib/pq"
)

// isDatabaseDoesNotExistError reports whether err was caused by connecting to or
// querying a PostgreSQL database that no longer exists (SQLSTATE 3D000,
// invalid_catalog_name). Read functions use it to prune resources whose database
// was dropped out-of-band instead of failing the whole refresh.
//
// It only matches when the driver exposes a *pq.Error; for any other error (or a
// driver that does not, such as some gocloud schemes) it returns false, so the
// caller keeps its existing error handling.
func isDatabaseDoesNotExistError(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "3D000" // invalid_catalog_name
	}
	return false
}

func PGResourceFunc(fn func(*DBConnection, *schema.ResourceData) error) func(*schema.ResourceData, any) error {
	return func(d *schema.ResourceData, meta any) error {
		client := meta.(*Client)

		db, err := client.Connect()
		if err != nil {
			return err
		}

		return fn(db, d)
	}
}

// PGResourceWriteFunc wraps the Create/Update/Delete function of a resource
// that writes to the database named by its `database` attribute (the provider
// database when unset). After fn returns, whatever its outcome, the catalog
// snapshot of that database is dropped, so no later Read is served privileges
// from before the write. Resources whose writes touch none of the snapshot's
// catalogs (publications, subscriptions, replication slots, servers, user
// mappings, security labels) keep using PGResourceFunc.
func PGResourceWriteFunc(fn func(*DBConnection, *schema.ResourceData) error) func(*schema.ResourceData, any) error {
	return func(d *schema.ResourceData, meta any) error {
		client := meta.(*Client)
		defer invalidateCatalogSnapshot(client, getDatabase(d, client.databaseName))
		return PGResourceFunc(fn)(d, meta)
	}
}

// PGResourceClusterWriteFunc is PGResourceWriteFunc for resources that write
// cluster-wide catalogs (roles, memberships, databases): every catalog
// snapshot is dropped after fn returns.
func PGResourceClusterWriteFunc(fn func(*DBConnection, *schema.ResourceData) error) func(*schema.ResourceData, any) error {
	return func(d *schema.ResourceData, meta any) error {
		defer invalidateCatalogSnapshots()
		return PGResourceFunc(fn)(d, meta)
	}
}

// QueryAble is a DB connection (sql.DB/Tx)
type QueryAble interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func isMemberOfRole(db QueryAble, setOption bool, role, member string) (bool, error) {
	var _rez int

	query := "SELECT 1 FROM pg_auth_members WHERE pg_get_userbyid(roleid) = $1 AND pg_get_userbyid(member) = $2"
	if setOption {
		query += " AND set_option"
	}

	err := db.QueryRow(query, role, member).Scan(&_rez)
	switch {
	case err == sql.ErrNoRows:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("could not read role membership: %w", err)
	}

	return true, nil
}

// grantRoleMembership grants the role *role* to the user *member*.
// It returns false if the grant is not needed because the user is already
// a member of this role.
func grantRoleMembership(db QueryAble, setOption bool, role, member string) (bool, error) {
	if member == role {
		return false, nil
	}

	isMember, err := isMemberOfRole(db, setOption, role, member)
	if err != nil {
		return false, err
	}

	if isMember {
		log.Printf("grantRoleMembership: %s is already a member of %s, nothing to do", member, role)
		return false, nil
	}

	log.Printf("grantRoleMembership: granting %s to %s", role, member)

	sql := fmt.Sprintf("GRANT %s TO %s", pq.QuoteIdentifier(role), pq.QuoteIdentifier(member))
	if _, err := db.Exec(sql); err != nil {
		return false, fmt.Errorf("error granting role %s to %s: %w", role, member, err)
	}
	return true, nil
}

// revokeRoleMembership revokes the role *role* from the user *member*.
// It returns false if the revoke is not needed because the user is not a member of this role.
func revokeRoleMembership(db QueryAble, setOption bool, role, member string) (bool, error) {
	if member == role {
		return false, nil
	}

	isMember, err := isMemberOfRole(db, setOption, role, member)
	if err != nil {
		return false, err
	}
	if !isMember {
		return false, nil
	}

	log.Printf("revokeRoleMembership: Revoke %s from %s", role, member)

	sql := fmt.Sprintf("REVOKE %s FROM %s", pq.QuoteIdentifier(role), pq.QuoteIdentifier(member))
	if _, err := db.Exec(sql); err != nil {
		return false, fmt.Errorf("error revoking role %s from %s: %w", role, member, err)
	}
	return true, nil
}

// withRolesGranted temporarily grants, if needed, the roles specified to connected user
// (i.e.: the admin configure in the provider) and revoke them as soon as the
// callback func has finished.
//
// For a non-superuser it takes the membership locks of roles (membershipLocks)
// and keeps them until txn ends: the caller must commit txn with commitTxn and
// defer deferredRollback(txn).
func withRolesGranted(db *DBConnection, txn *sql.Tx, roles []string, fn func() error) error {
	return withRolesGrantedOrDirect(db, txn, roles, nil, fn)
}

// withRolesGrantedOrDirect is withRolesGranted for callers that may not need
// every membership: when the current user cannot become a member of some
// roles (on PostgreSQL 16+ granting a role needs ADMIN OPTION on it, and a
// role that is already a member of the current user, even indirectly, cannot
// be granted to it), directGrant is asked whether fn can run without them
// (e.g. the current user holds the privileges WITH GRANT OPTION). directGrant
// runs after the other memberships have been taken. A nil directGrant, or one
// that answers false, makes it an error naming the blocked roles.
func withRolesGrantedOrDirect(db *DBConnection, txn *sql.Tx, roles []string, directGrant func() (bool, error), fn func() error) error {
	// No roles asked, execute the function directly
	if len(roles) == 0 {
		return fn()
	}

	setOption := db.featureSupported(featureAuthMembersSetOption)

	currentUser, err := db.currentUser(txn)
	if err != nil {
		return err
	}

	// The rolsuper of the login role is memoized per pool; when it is not
	// known yet, fetch it together with the requested roles.
	superuser, known := db.cachedSuperuser()
	if known && superuser {
		log.Printf("withRolesGranted: current user %s is superuser, no need to grant roles", currentUser)
		return fn()
	}

	// Fetch rolsuper for the requested roles (and the current user if needed)
	// in a single round-trip instead of one query per role.
	lookup := roles
	if !known {
		lookup = append([]string{currentUser}, roles...)
	}
	superusers, err := getRolesSuperuser(txn, lookup)
	if err != nil {
		return err
	}

	if !known {
		superuser, err = lookupSuperuser(superusers, currentUser)
		if err != nil {
			return err
		}
		db.storeSuperuser(superuser)
	}
	if superuser {
		log.Printf("withRolesGranted: current user %s is superuser, no need to grant roles", currentUser)
		return fn()
	}

	// Membership rows are cluster-wide, the caller's advisory locks are not:
	// serialize with other databases' transactions on the same roles until
	// txn ends (see membershipLocks).
	if !lockMembershipsForTxn(txn, roles) {
		return fmt.Errorf("withRolesGranted: transaction already holds membership locks for other roles than %v", roles)
	}

	states, err := getRoleMembershipStates(txn, setOption, currentUser, roles)
	if err != nil {
		return err
	}

	var grantedRoles []string
	var revokedRoles []string
	var blocked []blockedRole

	for _, role := range roles {
		// We need to check if the role we want to grant is a superuser
		// in this case Postgres disallows to grant it to a current user which is not superuser.
		superuser, err := lookupSuperuser(superusers, role)
		if err != nil {
			return err
		}
		if superuser {
			// Without the membership, the GRANT/REVOKE of a caller that can
			// grant directly would only raise a WARNING and change nothing
			// unless the current user holds the privileges WITH GRANT
			// OPTION: let directGrant decide (#114).
			if directGrant != nil {
				blocked = append(blocked, blockedRole{
					role:      role,
					reason:    fmt.Sprintf("%s is a superuser and cannot be granted to %s", pq.QuoteIdentifier(role), pq.QuoteIdentifier(currentUser)),
					superuser: true,
				})
				continue
			}
			log.Printf("withRolesGranted: WARN role %s could not be granted to current user (%s) as it's a superuser", role, currentUser)
			continue
		}

		// We also need to check if the reverse relationship does not exist.
		// e.g.: We want to temporary `GRANT foo TO postgres` so `postgres` become a member of role `foo`
		// in order to manipulate its objects/privileges.
		// But PostgreSQL prevents `foo` to be a member of the role `postgres`,
		// and for `postgres` to be a member of the role `foo`, at the same time.
		// In this case we will temporarily revoke this privilege.
		// So, the following queries will happen (in the same transaction):
		//  - REVOKE postgres FROM foo
		//  - GRANT foo TO postgres
		//
		//     Here we execute the wrapped function `fn`
		//
		//  - REVOKE foo FROM postgres
		//  - GRANT postgres TO foo
		//
		// When foo is a member of postgres through another role, or the
		// membership cannot be granted (PostgreSQL 16+ needs ADMIN OPTION on
		// foo), foo is blocked and directGrant decides.
		state := states[role]
		switch state.action() {
		case membershipSkip:
			log.Printf("withRolesGranted: %s can already act as %s, nothing to grant", currentUser, role)
			continue

		case membershipBlocked:
			reason := fmt.Sprintf("%s is a member of %s", pq.QuoteIdentifier(role), pq.QuoteIdentifier(currentUser))
			chain, err := membershipChain(txn, role, currentUser)
			if err != nil {
				return err
			}
			if len(chain) > 0 {
				reason += " through " + strings.Join(chain, " -> ")
			}
			reason += ", and PostgreSQL does not allow circular memberships"
			blocked = append(blocked, blockedRole{role: role, reason: reason, circular: true})
			continue

		case membershipTryGrant:
			grantErr, err := tryTakeMembership(txn, currentUser, role, state.reverseDirect)
			if err != nil {
				return err
			}
			if grantErr != nil {
				log.Printf("withRolesGranted: could not grant %s to %s: %v", role, currentUser, grantErr)
				blocked = append(blocked, blockedRole{
					role:   role,
					reason: fmt.Sprintf("granting %s to it failed: %v", pq.QuoteIdentifier(role), grantErr),
				})
				continue
			}

		case membershipGrant:
			if err := takeMembership(txn, currentUser, role, state.reverseDirect); err != nil {
				return err
			}
		}

		if state.reverseDirect {
			revokedRoles = append(revokedRoles, role)
		}
		grantedRoles = append(grantedRoles, role)
	}

	if len(blocked) > 0 {
		ok := false
		if directGrant != nil {
			if ok, err = directGrant(); err != nil {
				return err
			}
		}
		if !ok {
			return blockedRolesError(currentUser, blocked, directGrant != nil)
		}
		for _, b := range blocked {
			log.Printf("withRolesGranted: %s is not a member of %s but holds the privileges WITH GRANT OPTION, granting them directly", currentUser, b.role)
		}
	}

	// Execute the wrapped function
	if err := fn(); err != nil {
		return err
	}

	// Revoke the temporary granted roles.
	for _, role := range grantedRoles {
		if _, err := revokeRoleMembership(txn, setOption, role, currentUser); err != nil {
			return err
		}
	}

	// Grant back the temporary revoked role.
	for _, role := range revokedRoles {
		// check if the role has not been deleted by the wrapped function
		exists, err := roleExists(txn, role)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if _, err := grantRoleMembership(txn, setOption, currentUser, role); err != nil {
			return err
		}
	}

	return nil
}

func sliceContainsStr(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// allowedPrivileges is the list of privileges allowed per object types in Postgres.
// see: https://www.postgresql.org/docs/current/sql-grant.html
var allowedPrivileges = map[string][]string{
	"database":             {"ALL", "CREATE", "CONNECT", "TEMPORARY"},
	"table":                {"ALL", "SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"},
	"sequence":             {"ALL", "USAGE", "SELECT", "UPDATE"},
	"schema":               {"ALL", "CREATE", "USAGE"},
	"function":             {"ALL", "EXECUTE"},
	"procedure":            {"ALL", "EXECUTE"},
	"routine":              {"ALL", "EXECUTE"},
	"type":                 {"ALL", "USAGE"},
	"foreign_data_wrapper": {"ALL", "USAGE"},
	"foreign_server":       {"ALL", "USAGE"},
	"column":               {"ALL", "SELECT", "INSERT", "UPDATE", "REFERENCES"},
}

// allowedPrivilegesForObjectType returns the allowed privileges for a given object type,
// including version-specific privileges (e.g. MAINTAIN for PG >= 17).
// If db is nil, only base privileges are returned.
func allowedPrivilegesForObjectType(objectType string, db *DBConnection) []string {
	base, ok := allowedPrivileges[objectType]
	if !ok {
		return nil
	}
	if objectType == "table" && db != nil && db.featureSupported(featureMaintainPrivilege) {
		extended := make([]string, len(base))
		copy(extended, base)
		return append(extended, "MAINTAIN")
	}
	return base
}

// validatePrivileges checks that privileges to apply are allowed for this object type.
func validatePrivileges(db *DBConnection, d *schema.ResourceData) error {
	objectType := d.Get("object_type").(string)
	privileges := d.Get("privileges").(*schema.Set).List()

	allowed := allowedPrivilegesForObjectType(objectType, db)
	if allowed == nil {
		return fmt.Errorf("unknown object type %s", objectType)
	}

	for _, priv := range privileges {
		if !sliceContainsStr(allowed, priv.(string)) {
			return fmt.Errorf("%s is not an allowed privilege for object type %s", priv, objectType)
		}
	}
	return nil
}

func resourcePrivilegesEqual(granted *schema.Set, db *DBConnection, d *schema.ResourceData) bool {
	objectType := d.Get("object_type").(string)
	wanted := d.Get("privileges").(*schema.Set)

	if granted.Equal(wanted) {
		return true
	}

	if !wanted.Contains("ALL") {
		return false
	}

	// implicit check: e.g. for object_type schema -> ALL == ["CREATE", "USAGE"]
	log.Printf("The wanted privilege is 'ALL'. therefore, we will check if the current privileges are ALL implicitly")
	implicits := []any{}
	for _, p := range allowedPrivilegesForObjectType(objectType, db) {
		if p != "ALL" {
			implicits = append(implicits, p)
		}
	}
	wantedSet := schema.NewSet(schema.HashString, implicits)
	return granted.Equal(wantedSet)
}

func pgArrayToSet(arr pq.ByteaArray) *schema.Set {
	s := make([]any, len(arr))
	for i, v := range arr {
		s[i] = string(v)
	}
	return schema.NewSet(schema.HashString, s)
}

func stringSliceToSet(slice []string) *schema.Set {
	s := make([]any, len(slice))
	for i, v := range slice {
		s[i] = v
	}
	return schema.NewSet(schema.HashString, s)
}

func quoteIdentifyIdent(ident string) string {
	// When passing a function with arguments like "test(text, char)" this will correctly parse it to "test"(text, char).
	// If we were to add quotes around the whole ident postgres would not be able to find the function.
	// Usually specifying parameters of a function is not necessary, but postgres allows function overloading where it
	// identifies the function by its parameters allowing the developer to have multiple functions with the same name.
	// Information:
	// https://en.wikipedia.org/wiki/Function_overloading
	// https://stackoverflow.com/a/48640797

	// Split on the first "(" only: the argument list may itself contain
	// parentheses (e.g. "f(numeric(10,2))").
	name, args, hasArgs := strings.Cut(ident, "(")
	if !hasArgs {
		return pq.QuoteIdentifier(name)
	}

	return pq.QuoteIdentifier(name) + "(" + args
}

func setToPgIdentList(schema string, idents *schema.Set) string {
	quotedIdents := make([]string, idents.Len())
	for i, ident := range idents.List() {
		quotedIdents[i] = fmt.Sprintf(
			"%s.%s",
			pq.QuoteIdentifier(schema), quoteIdentifyIdent(ident.(string)),
		)
	}
	return strings.Join(quotedIdents, ",")
}

func setToPgIdentListWithoutSchema(idents *schema.Set) string {
	quotedIdents := make([]string, idents.Len())
	for i, ident := range idents.List() {
		quotedIdents[i] = pq.QuoteIdentifier(ident.(string))
	}
	return strings.Join(quotedIdents, ",")
}

func setToPgIdentSimpleList(idents *schema.Set) string {
	quotedIdents := make([]string, idents.Len())
	for i, ident := range idents.List() {
		quotedIdents[i] = ident.(string)
	}
	return strings.Join(quotedIdents, ",")
}

// initConnection starts a new DB connection on the specified database, if necessary
// If the database is specified and different from the one configured in the provider,
// we need to create a new connection pool, which is done here
// Most call sites should call startTransaction directly instead, however, initConnection is required
// whenever we need to run queries without a transaction
func initConnection(client *Client, database string) (*DBConnection, error) {
	if database != "" && database != client.databaseName {
		client = client.config.NewClient(database)
	}
	db, err := client.Connect()
	if err != nil {
		return nil, err
	}

	return db, nil
}

// startTransaction starts a new DB transaction on the specified database.
// If the database is specified and different from the one configured in the provider,
// it will create a new connection pool if needed.
func startTransaction(client *Client, database string) (*sql.Tx, error) {
	db, err := initConnection(client, database)
	if err != nil {
		return nil, err
	}

	txn, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("could not start transaction: %w", err)
	}

	return txn, nil
}

func roleExists(txn *sql.Tx, rolname string) (bool, error) {
	_, exists, err := roleOIDAndExists(txn, rolname)
	if err != nil {
		return false, fmt.Errorf("could not check if role exists: %w", err)
	}

	return exists, nil
}

func schemaExists(txn *sql.Tx, schemaname string) (bool, error) {
	err := txn.QueryRow("SELECT 1 FROM pg_namespace WHERE nspname=$1", schemaname).Scan(&schemaname)
	switch {
	case err == sql.ErrNoRows:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("could not check if schema exists: %w", err)
	}

	return true, nil
}

func getCurrentUser(db QueryAble) (string, error) {
	var currentUser string
	err := db.QueryRow("SELECT CURRENT_USER").Scan(&currentUser)
	switch {
	case err == sql.ErrNoRows:
		return "", fmt.Errorf("SELECT CURRENT_USER returns now row, this is quite disturbing")
	case err != nil:
		return "", fmt.Errorf("error while looking for the current user: %w", err)
	}
	return currentUser, nil
}

// deferredRollback can be used to rollback a transaction in a defer.
// It will log an error if it fails
func deferredRollback(txn *sql.Tx) {
	// After the rollback: the membership locks protect the rows the
	// transaction changed until it has ended.
	defer releaseMembershipLocks(txn)
	err := txn.Rollback()
	switch {
	case err == sql.ErrTxDone:
		// transaction has already been committed or rolled back
		log.Printf("[DEBUG]: %v", err)
	case err != nil:
		log.Printf("[ERR] could not rollback transaction: %v", err)
	}
}

func getDatabase(d *schema.ResourceData, databaseName string) string {
	if v, ok := d.GetOk(extDatabaseAttr); ok {
		databaseName = v.(string)
	}

	return databaseName
}

func getDatabaseOwner(db QueryAble, database string) (string, error) {
	dbQueryString := "$1"
	dbQueryValues := []any{database}

	// Empty means current DB
	if database == "" {
		dbQueryString = "current_database()"
		dbQueryValues = []any{}

	}
	query := fmt.Sprintf(`
SELECT rolname
  FROM pg_database
  JOIN pg_roles ON datdba = pg_roles.oid
  WHERE datname = %s
`, dbQueryString)
	var owner string

	err := db.QueryRow(query, dbQueryValues...).Scan(&owner)
	switch {
	case err == sql.ErrNoRows:
		return "", fmt.Errorf("could not find database '%s' while looking for owner", database)
	case err != nil:
		return "", fmt.Errorf("error while looking for the owner of database '%s': %w", database, err)
	}
	return owner, nil
}

func getSchemaOwner(db QueryAble, schemaName string) (string, error) {
	query := `
SELECT rolname
  FROM pg_namespace
  JOIN pg_roles ON nspowner = pg_roles.oid
  WHERE nspname = $1
`
	var owner string

	err := db.QueryRow(query, schemaName).Scan(&owner)
	switch {
	case err == sql.ErrNoRows:
		return "", fmt.Errorf("could not find schema '%s' while looking for owner", schemaName)
	case err != nil:
		return "", fmt.Errorf("error while looking for the owner of schema '%s': %w", schemaName, err)
	}
	return owner, nil
}

// ownerRelkinds lists the pg_class.relkind values a GRANT of the given
// object_type can touch. ON TABLE (and ON ALL TABLES IN SCHEMA) also covers
// views, materialized views, partitioned and foreign tables; column grants are
// on any of those. Used for the owners lookup and by the grant Read and import.
var ownerRelkinds = map[string][]string{
	"table":    {"r", "p", "v", "m", "f"},
	"column":   {"r", "p", "v", "m", "f"},
	"sequence": {"S"},
}

// ownerProkinds lists the pg_proc.prokind values a GRANT of the given
// object_type can touch (ALL FUNCTIONS covers aggregates and window functions
// but not procedures; ALL ROUTINES covers everything).
var ownerProkinds = map[string][]string{
	"function":  {"f", "a", "w"},
	"procedure": {"p"},
	"routine":   {"f", "a", "w", "p"},
}

// notExtensionMember returns an SQL condition that is true when the object
// with OID oidExpr in the given system catalog (pg_class or pg_proc) is not a
// member of an extension (a pg_depend row with deptype 'e').
//
// A grant on all objects of a type in a schema (empty objects) leaves
// extension members out: they belong to the extension, not to the schema's
// application, and are often owned by a superuser the provider cannot act as
// (pg_stat_statements created on Amazon RDS belongs to rdsadmin). The owners
// lookup, the grant option check and the Reads skip them, and the GRANT and
// REVOKE list the other objects when there are members (allObjectsTargets),
// so such a grant neither fails on them nor reports drift for them. Listing an
// extension member in objects manages it like any other object.
func notExtensionMember(catalog, oidExpr string) string {
	return "NOT " + extensionMember(catalog, oidExpr)
}

// extensionMember is the negation of notExtensionMember.
func extensionMember(catalog, oidExpr string) string {
	return "EXISTS (SELECT 1 FROM pg_catalog.pg_depend dep WHERE dep.classid = 'pg_catalog." + catalog +
		"'::regclass AND dep.objid = " + oidExpr + " AND dep.deptype = 'e')"
}

// notExcluded returns the condition (" AND ...") leaving the objects named in
// excluded out of a query on all objects of a schema, and args with its bind
// argument appended. Without excluded names, both are unchanged.
func notExcluded(nameColumn string, excluded []string, args []any) (string, []any) {
	if len(excluded) == 0 {
		return "", args
	}
	args = append(args, pq.Array(excluded))
	return fmt.Sprintf(" AND %s <> ALL($%d)", nameColumn, len(args)), args
}

// buildObjectsOwnersQuery returns the query listing the distinct owners of the
// objects of objectType in schemaName. When objects is not empty only those
// objects are considered; function-like objects may carry an argument
// signature, which is stripped since owners are matched by name. When it is
// empty, extension members (see notExtensionMember) and the objects named in
// excluded are left out.
func buildObjectsOwnersQuery(schemaName, objectType string, objects, excluded []string) (string, []any) {
	var query string
	var nameColumn, catalog string
	var kinds []string

	if relkinds, ok := ownerRelkinds[objectType]; ok {
		kinds = relkinds
		nameColumn, catalog = "pg_class.relname", "pg_class"
		query = `
SELECT DISTINCT pg_roles.rolname
FROM pg_class
JOIN pg_namespace ON pg_namespace.oid = pg_class.relnamespace
JOIN pg_roles ON pg_roles.oid = pg_class.relowner
WHERE pg_namespace.nspname = $1 AND pg_class.relkind = ANY($2)`
	} else {
		kinds = ownerProkinds[objectType]
		nameColumn, catalog = "pg_proc.proname", "pg_proc"
		query = `
SELECT DISTINCT pg_roles.rolname
FROM pg_proc
JOIN pg_namespace ON pg_namespace.oid = pg_proc.pronamespace
JOIN pg_roles ON pg_roles.oid = pg_proc.proowner
WHERE pg_namespace.nspname = $1 AND pg_proc.prokind = ANY($2)`
	}
	args := []any{schemaName, pq.Array(kinds)}

	if len(objects) > 0 {
		names := make([]string, 0, len(objects))
		for _, object := range objects {
			if i := strings.Index(object, "("); i >= 0 {
				object = strings.TrimSpace(object[:i])
			}
			names = append(names, object)
		}
		query += " AND " + nameColumn + " = ANY($3)"
		args = append(args, pq.Array(names))
	} else {
		query += " AND " + notExtensionMember(catalog, catalog+".oid")
		var filter string
		filter, args = notExcluded(nameColumn, excluded, args)
		query += filter
	}

	return query, args
}

// getObjectsOwners retrieves the owners of the objects of objectType in the
// specified schema (only the listed objects when objects is not empty,
// otherwise all of them but the excluded ones).
func getObjectsOwners(db QueryAble, schemaName, objectType string, objects, excluded []string) ([]string, error) {
	if _, ok := ownerRelkinds[objectType]; !ok {
		if _, ok := ownerProkinds[objectType]; !ok {
			return nil, fmt.Errorf("cannot look up owners for object type %q", objectType)
		}
	}

	query, args := buildObjectsOwnersQuery(schemaName, objectType, objects, excluded)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("error while looking for owners of %ss in schema '%s': %w", objectType, schemaName, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("[WARN] could not close rows while looking for owners in schema '%s': %v", schemaName, err)
		}
	}()

	var owners []string
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, fmt.Errorf("could not scan %s owner: %w", objectType, err)
		}
		owners = append(owners, owner)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error while looking for owners of %ss in schema '%s': %w", objectType, schemaName, err)
	}

	return owners, nil
}

func resolveOwners(db QueryAble, owners []string) ([]string, error) {
	resolvedOwners := []string{}
	for _, owner := range owners {
		if owner == "pg_database_owner" {
			var err error
			owner, err = getDatabaseOwner(db, "")
			if err != nil {
				return nil, err
			}
		}
		resolvedOwners = append(resolvedOwners, owner)
	}

	return resolvedOwners, nil
}

// getRolesSuperuser returns the rolsuper attribute of the given roles, fetched
// with a single query. Roles that do not exist are absent from the result.
func getRolesSuperuser(db QueryAble, roles []string) (map[string]bool, error) {
	rows, err := db.Query("SELECT rolname, rolsuper FROM pg_roles WHERE rolname = ANY($1)", pq.Array(roles))
	if err != nil {
		return nil, fmt.Errorf("could not check if roles %v are superuser: %w", roles, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("error closing rows: %v", err)
		}
	}()

	superusers := make(map[string]bool, len(roles))
	for rows.Next() {
		var rolname string
		var superuser bool
		if err := rows.Scan(&rolname, &superuser); err != nil {
			return nil, fmt.Errorf("could not scan superuser attribute: %w", err)
		}
		superusers[rolname] = superuser
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not check if roles %v are superuser: %w", roles, err)
	}

	return superusers, nil
}

// lookupSuperuser reads a role from the result of getRolesSuperuser.
// A missing role yields the same error a per-role rolsuper lookup returned.
func lookupSuperuser(superusers map[string]bool, role string) (bool, error) {
	superuser, ok := superusers[role]
	if !ok {
		return false, fmt.Errorf("could not check if role %s is superuser: %w", role, sql.ErrNoRows)
	}
	return superuser, nil
}

const publicRole = "public"

func getRoleOID(db QueryAble, role string) (uint32, error) {
	if role == publicRole {
		return 0, nil
	}

	oid, exists, err := roleOIDAndExists(db, role)
	if err == nil && !exists {
		err = sql.ErrNoRows
	}
	if err != nil {
		return 0, fmt.Errorf("could not find oid for role %s: %w", role, err)
	}
	return oid, nil
}

// roleOIDAndExists looks up a role in pg_roles with a single query and returns
// its OID and whether it exists. A missing role is not an error (0, false, nil).
// Unlike getRoleOID, the pseudo-role "public" is not special-cased: it has no
// pg_roles row, so it is reported as not existing.
func roleOIDAndExists(db QueryAble, role string) (uint32, bool, error) {
	var oid uint32
	err := db.QueryRow("SELECT oid FROM pg_roles WHERE rolname = $1", role).Scan(&oid)
	switch {
	case err == sql.ErrNoRows:
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	return oid, true, nil
}

// pgLockRole locks a role and all its members, for the paths that change role
// memberships (dropping or altering a role). Grant and default privileges
// writes change ACLs, not memberships: they lock the role alone, then the
// objects they change (pgLockGranteeAndObjects, grant_locks.go).
func pgLockRole(txn *sql.Tx, role string) error {
	// Disable statement timeout for this connection otherwise the lock could fail
	if _, err := txn.Exec("SET statement_timeout = 0"); err != nil {
		return fmt.Errorf("could not disable statement_timeout: %w", err)
	}
	if _, err := txn.Exec(roleLockQuery("pg_advisory_xact_lock"), role); err != nil {
		return fmt.Errorf("could not get advisory locks for role %s and its members: %w", role, err)
	}

	return nil
}

// roleLockQuery returns the statement that takes lockFunc (pg_advisory_lock or
// pg_advisory_xact_lock) on a role and on all of its members, in one statement
// ordered by OID.
//
// The keys of two roles overlap as soon as they share a member, and since
// PostgreSQL 16 a non-superuser with CREATEROLE is a member (ADMIN OPTION) of
// every role it creates, so the provider's own login role is in almost every
// set. Taking the role lock first and then the members in catalog order let
// two transactions take shared keys in opposite orders ("deadlock detected").
// One global order for all keys avoids that.
func roleLockQuery(lockFunc string) string {
	return fmt.Sprintf(`SELECT %s(oid::bigint) FROM (
	SELECT oid FROM pg_roles WHERE rolname = $1
	UNION
	SELECT member FROM pg_auth_members JOIN pg_roles ON roleid = pg_roles.oid WHERE rolname = $1
) AS keys ORDER BY oid`, lockFunc)
}

// singleConn runs queries on one connection pinned from a pool, so a caller
// holding session state on it (advisory locks) never needs a second connection.
type singleConn struct {
	ctx  context.Context
	conn *sql.Conn
}

func (c *singleConn) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(c.ctx, query, args...)
}

func (c *singleConn) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(c.ctx, query, args...)
}

func (c *singleConn) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(c.ctx, query, args...)
}

func (c *singleConn) Begin() (*sql.Tx, error) {
	return c.conn.BeginTx(c.ctx, nil)
}

// lockRoleConn takes a single connection from db and acquires on it the
// advisory locks pgLockRole takes on role and its members. Everything that has
// to run under the lock must use the returned connection; release (to be
// deferred) unlocks and gives the connection back.
//
// pgLockRole needs a transaction, so a caller that also runs statements outside
// of it (CREATE/DROP DATABASE cannot run in a transaction block) would need a
// second connection from the same pool while the first one is pinned by the
// lock transaction, and waits forever once the pool is exhausted
// (max_connections). Here the locks are session-level ones on the same keys:
// session and transaction-level advisory locks on the same key conflict with
// each other, so this still serializes with pgLockRole callers.
//
// If the session cannot be cleaned up, the connection is discarded instead of
// going back to the pool.
func lockRoleConn(db *DBConnection, role string) (*singleConn, func(), error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get a database connection: %w", err)
	}
	c := &singleConn{ctx: ctx, conn: conn}

	if err := pgLockRoleSession(c, role); err != nil {
		// The session may hold part of the locks or still have
		// statement_timeout disabled.
		discardConn(conn)
		return nil, nil, err
	}

	release := func() {
		if _, err := c.Exec("SELECT pg_advisory_unlock_all()"); err != nil {
			log.Printf("[ERR] could not release advisory locks for role %s, discarding the connection: %v", role, err)
			discardConn(conn)
			return
		}
		if err := conn.Close(); err != nil {
			log.Printf("[ERR] could not release database connection: %v", err)
		}
	}
	return c, release, nil
}

// pgLockRoleSession is the session-level counterpart of pgLockRole: same lock
// keys (the role OID and the OIDs of its members), held until released with
// pg_advisory_unlock_all. statement_timeout is disabled only while waiting for
// the locks.
func pgLockRoleSession(conn QueryAble, role string) error {
	// Disable statement timeout for this connection otherwise the lock could fail
	if _, err := conn.Exec("SET statement_timeout = 0"); err != nil {
		return fmt.Errorf("could not disable statement_timeout: %w", err)
	}
	if _, err := conn.Exec(roleLockQuery("pg_advisory_lock"), role); err != nil {
		return fmt.Errorf("could not get advisory locks for role %s and its members: %w", role, err)
	}

	if _, err := conn.Exec("RESET statement_timeout"); err != nil {
		return fmt.Errorf("could not restore statement_timeout: %w", err)
	}

	return nil
}

// discardConn closes the underlying connection of conn instead of returning
// it to the pool (which is all sql.Conn.Close does), for sessions left in an
// unknown state.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// revokeRoleMembershipDeferred revokes a membership granted for the duration
// of an operation, to be deferred. A failure is logged and does not fail the
// operation.
func revokeRoleMembershipDeferred(db QueryAble, setOption bool, role, member string) {
	if _, err := revokeRoleMembership(db, setOption, role, member); err != nil {
		log.Printf("[ERR] could not revoke role %s from %s: %v", role, member, err)
	}
}

func arrayDifference(a, b []any) (diff []any) {
	m := make(map[any]bool)

	for _, item := range b {
		m[item] = true
	}

	for _, item := range a {
		if _, ok := m[item]; !ok {
			diff = append(diff, item)
		}
	}
	return
}

func isUniqueArr(arr []any) (any, bool) {
	keys := make(map[any]bool, len(arr))
	for _, entry := range arr {
		if _, value := keys[entry]; value {
			return entry, false
		}
		keys[entry] = true
	}
	return nil, true
}

func findStringSubmatchMap(expression string, text string) map[string]string {

	r := regexp.MustCompile(expression)

	parts := r.FindStringSubmatch(text)

	paramsMap := make(map[string]string)
	for i, name := range r.SubexpNames() {
		if i > 0 && i <= len(parts) {
			paramsMap[name] = parts[i]
		}
	}

	return paramsMap
}

func defaultDiffSuppressFunc(k, old, new string, d *schema.ResourceData) bool {
	return old == new
}

// quoteTable can quote a table name with or without a schema prefix
// Example:
//
//	my_table -> "my_table"
//	public.my_table -> "public"."my_table"
func quoteTableName(tableName string) string {
	parts := strings.Split(tableName, ".")
	for i := range parts {
		parts[i] = pq.QuoteIdentifier(parts[i])
	}
	return strings.Join(parts, ".")
}
