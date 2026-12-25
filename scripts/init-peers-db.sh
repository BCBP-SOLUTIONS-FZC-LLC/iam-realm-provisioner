#!/bin/sh
# One-shot database setup for the compose "real" profile's peer services.
# Each repo's own init-db.sql creates its roles; this creates the database
# first when the script expects to run inside it.
set -eu

create_db() {
  if ! psql -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$1'" | grep -q 1; then
    psql -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $1"
  fi
}

create_db org_membership
psql -d org_membership -v ON_ERROR_STOP=1 -f /peers/org_membership.sql

create_db serviceaccount
psql -d serviceaccount -v ON_ERROR_STOP=1 -f /peers/serviceaccount.sql

# iam-catalog-admin and iam-audit-log ship no role script.
create_db audit
create_db catalog_admin
psql -d catalog_admin -v ON_ERROR_STOP=1 <<'SQL'
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'catalog_admin_app') THEN
    CREATE ROLE catalog_admin_app LOGIN PASSWORD 'changeme' SUPERUSER;
  END IF;
END $$;
ALTER DATABASE catalog_admin OWNER TO catalog_admin_app;
SQL
