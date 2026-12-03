#!/bin/bash

HERE=$(dirname $(readlink -f ${BASH_SOURCE:-${(%):-%N}}))

source "$HERE/switch_superuser.sh"

echo "Switching to an RDS-like environment"
psql -d postgres  > /dev/null <<EOS
BEGIN;
    CREATE role rds LOGIN CREATEDB CREATEROLE PASSWORD 'rds';
    -- On RDS, postgres user is member of these roles
    -- But it's not really needed for the tests and pg_monitor is
    -- not available on Postgres 8.x
    -- GRANT pg_monitor,pg_signal_backend TO rds;
    ALTER DATABASE postgres OWNER TO rds;
    ALTER SCHEMA public OWNER TO rds;
    -- Lets the non-superuser create foreign servers and user mappings
    -- (TestAccPostgresqlUserMapping_NonSuperuser), as on RDS.
    CREATE EXTENSION IF NOT EXISTS postgres_fdw;
    GRANT USAGE ON FOREIGN DATA WRAPPER postgres_fdw TO rds;
    DO \$\$
    BEGIN
        IF current_setting('server_version_num')::int >= 150000 THEN
            EXECUTE 'GRANT SET ON PARAMETER pgaudit.log TO rds';
        END IF;
    END
    \$\$;
COMMIT;
EOS

psql -d template1 > /dev/null <<EOS
BEGIN;
    ALTER SCHEMA public OWNER TO rds;
COMMIT;
EOS

export TF_ACC=true
export PGHOST=localhost
export PGPORT=${TESTACC_PORT:-25432}
export PGUSER=rds
export PGPASSWORD=rds
export PGSSLMODE=disable
export PGSUPERUSER=false
