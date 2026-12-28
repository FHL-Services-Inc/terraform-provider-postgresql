---
layout: "postgresql"
page_title: "PostgreSQL: postgresql_grant"
sidebar_current: "docs-postgresql-resource-postgresql_grant"
description: |-
  Creates and manages privileges given to a user for a database schema.
---

# postgresql\_grant

The ``postgresql_grant`` resource creates and manages privileges given to a user for a database schema.

See [PostgreSQL documentation](https://www.postgresql.org/docs/current/sql-grant.html)

~> **Note:** This resource needs Postgresql version 9 or above.
~> **Note:** Using column & table grants on the _same_ table with the _same_ privileges can lead to unexpected behaviours.

## Usage

```hcl
# Grant SELECT privileges on 2 tables
resource "postgresql_grant" "readonly_tables" {
  database    = "test_db"
  role        = "test_role"
  schema      = "public"
  object_type = "table"
  objects     = ["table1", "table2"]
  privileges  = ["SELECT"]
}

# Grant SELECT privileges on all tables of the schema but 2
resource "postgresql_grant" "readonly_most_tables" {
  database         = "test_db"
  role             = "test_role"
  schema           = "public"
  object_type      = "table"
  excluded_objects = ["secrets", "audit_log"]
  privileges       = ["SELECT"]
}

# Grant SELECT & INSERT privileges on 2 columns in 1 table
resource "postgresql_grant" "read_insert_column" {
  database    = "test_db"
  role        = "test_role"
  schema      = "public"
  object_type = "column"
  objects     = ["table1"]
  columns     = ["col1", "col2"]
  privileges  = ["UPDATE", "INSERT"]
}
```

## Argument Reference

* `role` - (Required) The name of the role to grant privileges on, Set it to "public" for all roles.
* `database` - (Required) The database to grant privileges on for this role. With `object_type = "database"` the provider does not connect to this database: the grant is read and written on the provider's own `database`, so it keeps working after `CONNECT` is revoked from `public`.
* `schema` - The database schema to grant privileges on for this role (Required except if object_type is "database")
* `object_type` - (Required) The PostgreSQL object type to grant the privileges on (one of: database, schema, table, sequence, function, procedure, routine, foreign_data_wrapper, foreign_server, column).
* `privileges` - (Required) The list of privileges to grant. There are different kinds of privileges: SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, CREATE, CONNECT, TEMPORARY, EXECUTE, and USAGE. An empty list could be provided to revoke all privileges for this role. When the objects covered by the grant drift apart, a refresh records a privilege held by only some of them as `"<PRIVILEGE> (on some objects only)"`, so the plan shows it until the next apply aligns every object. On refresh, an object whose privileges were never granted or revoked explicitly is read with its default privileges (`acldefault`): everything for its owner, `EXECUTE` for `public` on functions, `CONNECT` and `TEMPORARY` for `public` on databases.
* `objects` - (Optional) The objects upon which to grant the privileges. An empty list (the default) means to grant permissions on *all* objects of the specified type, except the members of extensions (see the notes below). You cannot specify this option if the `object_type` is `database` or `schema`. When `object_type` is `column`, only one value is allowed. For `function`, `procedure` and `routine`, an entry can carry an argument type list to select one overload (e.g. `"my_func(integer, text)"`); a bare name refers to the routine of that name (PostgreSQL requires it to be unique when granting). On refresh, each overload covered by the grant is checked: a signature entry checks that overload (any spelling PostgreSQL accepts for the types, e.g. `int4` or `integer`), a bare name every overload of that name, and an empty list every routine of the schema. `function` covers plain, aggregate and window functions, `procedure` only procedures, `routine` both. A listed routine that does not exist is not checked. Argument modes and names are accepted as in `GRANT` (e.g. `"my_func(IN x integer, OUT y text)"`, where `OUT` arguments are not part of the signature).
* `excluded_objects` - (Optional) The names of objects to leave out of a grant on all objects of a schema (see the notes below). Only for `object_type` `table`, `sequence`, `function`, `procedure` and `routine`, and not together with `objects`. Names are matched exactly; for routines, give the name without an argument list, which excludes every overload.
* `columns` - (Optional) The columns upon which to grant the privileges. Required when `object_type` is `column`. You cannot specify this option if the `object_type` is not `column`.
* `with_grant_option` - (Optional) Whether the recipient of these privileges can grant the same privileges to others. Defaults to false.

### Notes

* **`object_type = "table"` covers every kind of relation `GRANT ... ON TABLE`
  accepts:** ordinary and partitioned tables, views, materialized views and
  foreign tables, and so does `object_type = "column"`. This applies to
  reading the privileges back too: with `objects` empty, every such relation in
  the schema must have the configured privileges, and a missing privilege on
  any of them (for example on a view created after the grant, or revoked
  outside of Terraform) shows up as a change that the next apply grants
  again. Earlier versions only read back ordinary tables, so the first plan
  after upgrading can show such changes; a column grant on a view is no longer
  replaced on every plan.
* **`object_type = "database"` with a non-superuser provider:** PostgreSQL
  ignores (with only a warning) a `GRANT ... ON DATABASE` from a role that
  neither owns the database nor has grant option on it. As for schemas and
  tables, the provider therefore temporarily grants itself membership in the
  database owner while it runs the statement, and revokes it afterwards. The
  provider's role needs the right to grant the owner role to itself (`ADMIN
  OPTION` on it, or `CREATEROLE` before PostgreSQL 16).
* **Listed objects dropped outside of Terraform:** for `table`, `sequence`
  and `column` grants, removing or changing the grant revokes the privileges
  only on the listed objects that still exist, so dropping some of them
  outside of Terraform does not make the `REVOKE` fail. When none of them
  exists any more there is nothing to revoke and the grant is simply removed.
  Granting on a listed object that does not exist still fails.
* **Objects owned by a superuser, with a non-superuser provider:** a
  superuser role cannot be granted to the provider's role, so the provider
  runs the `GRANT`/`REVOKE` itself. That needs the managed privileges `WITH
  GRANT OPTION` on every target object (and `USAGE` on the schema of schema
  objects); without it the apply fails with an error saying so. Earlier
  versions ran the statement anyway, and PostgreSQL ignored it with only a
  warning: the apply succeeded without granting anything.
* **Extension members are left out of grants on all objects of a schema:**
  with `objects` empty, the tables, sequences and routines that belong to an
  extension installed in the schema (`pg_stat_statements`, `spatial_ref_sys`
  of PostGIS, ...) are not part of the grant. Their privileges are neither
  granted, revoked nor read, so they never show as drift, and the apply does
  not need to act as their owner, often a superuser (on Amazon RDS,
  `pg_stat_statements` belongs to `rdsadmin`). When the schema holds such
  members, the `GRANT`/`REVOKE` lists the other objects instead of using
  `ON ALL ... IN SCHEMA`. To manage the privileges of an extension member,
  list it in `objects`: it is then handled like any other object (and, with a
  non-superuser provider, its owner rules above apply). Seeing the query texts
  of other roles in `pg_stat_statements` is a matter of membership in
  `pg_read_all_stats` (see `postgresql_grant_role`), not of a grant on the
  view, which `PUBLIC` can read by default. Earlier versions included
  extension members: with a non-superuser provider a grant on all objects of
  a schema holding superuser-owned members failed.
* **`excluded_objects` are not managed by the grant:** their privileges are
  neither granted, revoked nor read, so privileges the role already has on
  them stay, and another `postgresql_grant` can manage them. Adding names to
  the list replaces the grant, which revokes the role's privileges on the newly
  excluded objects; until the new grant is created, the role has no access to
  the other objects either. Removing names updates the grant in place, in one
  transaction. Keep in mind that:
    * An excluded name that does not exist only logs a warning (visible with
      `TF_LOG=WARN`), so an object can be excluded before it is created. Check
      the spelling: with a typo, the object stays in the grant.
    * `postgresql_default_privileges` has no exclusions: it still grants
      privileges on an excluded object created later.
    * Excluding a partitioned table does not exclude its partitions; list them
      too.
    * When you exclude an object and add a grant on it for the same role in
      the same apply, add a `depends_on` from the new grant to this one.
      Otherwise the revoke can run after the new grant and undo it.
* Privileges are read with a single statement per resource, outside of a
  transaction.


## Examples

Revoke default accesses for public schema:

```hcl
resource "postgresql_grant" "revoke_public" {
  database    = "test_db"
  role        = "public"
  schema      = "public"
  object_type = "schema"
  privileges  = []
}
```

## Concurrency

Several `postgresql_grant` resources on the same objects (for example, one per
role, plus one for `public`) can be applied in parallel. Before it changes
privileges, a grant takes PostgreSQL advisory locks on the grantee role and on
the objects whose privileges it changes. Grants on the same objects then wait
for each other instead of failing with `tuple concurrently updated`:

* a grant on all objects of a type in a schema (no `objects`) waits for every
  other grant on objects of that type in that schema;
* grants on listed `objects` wait for each other only if they share an object;
* `function`, `procedure` and `routine` grants count as one type, and a
  `column` grant counts as a grant on its table.

Advisory locks are scoped to one database. Writers of the same objects always
run in the database the objects are in, so this covers parallel applies and
several Terraform processes. The members of the grantee are not locked. As a
last resort, a write that still fails with `tuple concurrently updated` (for
example because another tool changed the same privileges) is retried once.

When the provider user is not a superuser, a grant temporarily makes it a
member of the object owners. Role memberships are cluster-wide, so within one
provider configuration these temporary memberships are serialized per owner,
also against `postgresql_database` resources that create, drop or re-own a
database of the same owner. Separate provider configurations (aliases, or
another Terraform process) using the same login role are not serialized
against each other.

## Import

`postgresql_grant` can be imported using the resource ID, which is the
attributes joined with `_`:

* `<role>_<database>_<object_type>` for `object_type = "database"`,
* `<role>_<database>_<object_type>_<object>` for `foreign_data_wrapper` and `foreign_server`,
* `<role>_<database>_<schema>_<object_type>` for `schema`, and for `table`,
  `sequence`, `function`, `procedure` and `routine` grants on all objects of the schema
  (no `objects`),
* `<role>_<database>_<schema>_<object_type>_<object>[_<object>...]` for grants on
  listed `objects`, in any order.

Use `public` as the role for grants to `PUBLIC`. As names may contain `_`
themselves, the provider resolves the ID against the roles, databases, schemas
and objects that exist on the server; the import fails if no split of the ID
matches, or if more than one does (e.g. both `a_b` and `a` + `b` are tables of
the schema). Grants with `object_type = "column"` cannot be imported: their ID
does not identify the privilege.

`privileges` and `with_grant_option` are read from the server. For a grant
without `objects`, `privileges` is read from the objects of the schema the
same way as on refresh, so the imported grant only shows no changes if all of
them have the same privileges. The ID does not carry `excluded_objects`: the
import reads every object, and an `excluded_objects` in the configuration
replaces the grant on the next apply.

```hcl
import {
  to = postgresql_grant.readonly_tables
  id = "readonly_role_test_db_public_table"
}

import {
  to = postgresql_grant.readonly_two_tables
  id = "readonly_role_test_db_public_table_table1_table2"
}

import {
  to = postgresql_grant.connect_db
  id = "readonly_role_test_db_database"
}
```

or, with the CLI:

```
$ terraform import postgresql_grant.readonly_tables readonly_role_test_db_public_table
```
