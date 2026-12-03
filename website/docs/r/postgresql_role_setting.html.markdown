---
layout: "postgresql"
page_title: "PostgreSQL: postgresql_role_setting"
sidebar_current: "docs-postgresql-resource-postgresql_role_setting"
description: |-
  Manages a configuration parameter set for a role, optionally in one database.
---

# postgresql\_role\_setting

The ``postgresql_role_setting`` resource manages one configuration parameter set for an existing role,
for the whole role or for the role in one database:

* Create/Update: `ALTER ROLE <role> [IN DATABASE <database>] SET <parameter> TO '<value>'`
* Delete: `ALTER ROLE <role> [IN DATABASE <database>] RESET <parameter>`

The role does not have to be managed by Terraform, so the resource also works for roles
created outside of it, such as the administrative user of a managed database service.

See [PostgreSQL documentation](https://www.postgresql.org/docs/current/sql-alterrole.html)

## Usage

```hcl
resource "postgresql_role" "app" {
  name  = "app_user"
  login = true
}

resource "postgresql_role_setting" "app_work_mem" {
  role      = postgresql_role.app.name
  parameter = "work_mem"
  value     = "64MB"
}

resource "postgresql_role_setting" "app_work_mem_reporting" {
  role      = postgresql_role.app.name
  database  = "reporting"
  parameter = "work_mem"
  value     = "256MB"
}

resource "postgresql_role_setting" "app_audit" {
  role      = postgresql_role.app.name
  parameter = "pgaudit.log"
  value     = "read, write"
}
```

## Argument Reference

* `role` - (Required) The name of an existing role. Changing it forces a new resource.
* `database` - (Optional) The name of an existing database. When set, the parameter applies to
  the role only in this database (`ALTER ROLE ... IN DATABASE ...`). When unset, it applies to the
  role in every database. Changing it forces a new resource.
* `parameter` - (Required) The name of the configuration parameter in lower case, e.g. `work_mem`,
  `lock_timeout`, `pgaudit.log` or a custom parameter such as `app.settings.jwt_secret`. It is
  quoted as an identifier in the statements, so names such as `app.user` work too. Changing it
  forces a new resource.
* `value` - (Required) The value of the parameter. It is passed as a single string literal and
  stored by PostgreSQL exactly as written, so `read,write` and `read, write` are different values
  for Terraform.

## Behavior

* If the setting is changed outside of Terraform, the next plan shows the drift and apply restores it.
  If it is reset outside of Terraform, or the role or the database no longer exists, the resource is
  removed from the state and the next plan creates it again.
* Destroying the resource resets only this parameter; other settings of the role are kept.
  Destroying it when the role or the database is already gone is a no-op.

~> **Note:** `statement_timeout`, `idle_in_transaction_session_timeout` and `role` are managed by
the `postgresql_role` resource for the whole role, so this resource rejects them when `database` is
unset. They can be set for one database.

~> **Note:** Do not manage the same role, database and parameter with more than one resource.

~> **Note:** List parameters whose elements PostgreSQL quotes are not supported: `search_path`,
`temp_tablespaces`, `local_preload_libraries`, `session_preload_libraries`,
`shared_preload_libraries` and `unix_socket_directories`. PostgreSQL stores their elements quoted,
so the stored value would differ from the configured one. Use `postgresql_role.search_path` for
the search path of the whole role. Such parameters defined by an extension are not detected. Other
list parameters, such as `datestyle` (`"ISO, DMY"`) or `pgaudit.log` (`"read, write"`), are stored
as written.

## Permissions

A superuser can set any parameter. A non-superuser needs:

* `CREATEROLE`, and on PostgreSQL 16 and above the `ADMIN` option on the target role
  (granted automatically to the role that created it). Without it the error is
  `permission denied to alter role`.
* For a parameter that only a superuser can set, such as `pgaudit.log`: on PostgreSQL 15 and above,
  `GRANT SET ON PARAMETER <parameter> TO <user>`. Managed services usually allow it for their
  administrative role.

The `pgaudit` library must be loaded via `shared_preload_libraries` for `pgaudit.log` to have any
effect. Without it the server accepts any value as a placeholder parameter and does not validate it.

## Import

A setting can be imported using `<role>|<database>|<parameter>`, with an empty database for a
setting of the whole role:

```
$ terraform import postgresql_role_setting.app_work_mem 'app_user||work_mem'
$ terraform import postgresql_role_setting.app_work_mem_reporting 'app_user|reporting|work_mem'
```

Importing a setting that is not set fails.
