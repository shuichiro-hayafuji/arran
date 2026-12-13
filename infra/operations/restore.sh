#!/bin/bash
set -euo pipefail
. "$(dirname "$0")/common.sh"
# Download via an operator profile to a root-only directory first. The backup
# writer deliberately has no S3 read or delete permission.
: "${1:?Usage: restore.sh absolute-backup-directory arran_restore_NAME}"
: "${2:?Choose a new arran_restore_NAME database}"
[[ "$1" = /* && "$2" =~ ^arran_restore_[a-z0-9_]+$ && ${#2} -le 63 ]] || {
  echo "Require an absolute directory and a fresh arran_restore_* database" >&2; exit 1;
}
use_job=false
if [[ -e secrets/deletion-binding.json || -L secrets/deletion-binding.json || ${ARRAN_DELETION_JOURNAL_URL:-} = dynamodb ]]; then
  . ./release-state.sh
  release_lock
  [[ ! -e state/pending-release && ! -L state/pending-release ]] || exit 1
  use_job=true
fi
dir=$1
candidate=$2
# Accept exactly the checksum of the file passed to pg_restore.
[[ $(wc -l < "$dir/database.sha256") -eq 1 ]] && LC_ALL=C grep -Eq '^[0-9a-fA-F]{64}  database[.]dump$' "$dir/database.sha256" || { echo "Invalid database checksum manifest" >&2; exit 1; }
(cd "$dir" && sha256sum --check database.sha256)
# Only a database created by this invocation is eligible for failure cleanup.
created=false
cleanup_failure() {
  status=$?
  if (( status != 0 )) && [[ "$created" == true ]]; then
    dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "ALTER DATABASE $candidate ALLOW_CONNECTIONS false" || echo "Failed to disable candidate connections; operator intervention required" >&2
    dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "DO \$cleanup\$ DECLARE target record; deadline timestamptz := clock_timestamp() + interval '10 seconds'; failed boolean := false; BEGIN FOR target IN SELECT pid FROM pg_stat_activity WHERE datname = '$candidate' AND pid <> pg_backend_pid() LOOP IF NOT pg_terminate_backend(target.pid) THEN failed := true; END IF; END LOOP; LOOP PERFORM pg_stat_clear_snapshot(); EXIT WHEN NOT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = '$candidate' AND pid <> pg_backend_pid()); IF clock_timestamp() >= deadline THEN RAISE EXCEPTION 'candidate sessions remain after termination deadline'; END IF; PERFORM pg_sleep(0.1); END LOOP; IF failed THEN RAISE EXCEPTION 'candidate termination request failed'; END IF; END \$cleanup\$" || echo "Failed to terminate candidate sessions; operator intervention required" >&2
  fi
  exit "$status"
}
trap cleanup_failure EXIT
# Create with all connections disabled, eliminating the default PUBLIC CONNECT
# window. Never open the database if runtime has inherited CONNECT privileges.
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "CREATE DATABASE $2 WITH OWNER postgres ALLOW_CONNECTIONS false"
created=true
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "REVOKE ALL ON DATABASE $2 FROM PUBLIC; REVOKE CONNECT ON DATABASE $2 FROM arran_runtime; GRANT CONNECT ON DATABASE $2 TO arran_migrator; DO \$guard\$ BEGIN IF has_database_privilege('arran_runtime', '$2', 'CONNECT') THEN RAISE EXCEPTION 'runtime retains database CONNECT'; END IF; IF NOT has_database_privilege('arran_migrator', '$2', 'CONNECT') OR has_database_privilege('arran_migrator', '$2', 'CREATE') OR EXISTS (SELECT 1 FROM pg_roles r WHERE r.rolname IN ('arran_runtime', 'arran_migrator') AND (r.rolsuper OR r.rolcreatedb OR r.rolcreaterole OR r.rolreplication OR r.rolbypassrls)) OR EXISTS (SELECT 1 FROM pg_roles member JOIN pg_roles inherited ON inherited.oid <> member.oid AND pg_has_role(member.oid, inherited.oid, 'MEMBER') WHERE member.rolname IN ('arran_runtime', 'arran_migrator')) THEN RAISE EXCEPTION 'migrator has unsafe privileges'; END IF; END \$guard\$; ALTER DATABASE $2 ALLOW_CONNECTIONS true"
# The migrator may own restored schema objects, but must not own the database
# or be able to grant its CONNECT privilege to another role.
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d "$2" -c 'ALTER SCHEMA public OWNER TO arran_migrator'
# No --clean and no DROP: an existing database is never overwritten. Ignore
# dump ACLs, including any grants that would expose this candidate to runtime.
dc exec -T db pg_restore -U arran_migrator -d "$2" --no-owner --no-acl --exit-on-error --single-transaction < "$dir/database.dump"
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "DO \$guard\$ BEGIN IF has_database_privilege('arran_runtime', '$2', 'CONNECT') THEN RAISE EXCEPTION 'runtime gained database CONNECT'; END IF; END \$guard\$"
# Bind the maintenance connection to this fresh, isolated database. Never
# grant runtime table privileges before deletion replay has committed.
export ARRAN_DELETION_RESTORE_TOKEN
ARRAN_DELETION_RESTORE_TOKEN=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
[[ "$ARRAN_DELETION_RESTORE_TOKEN" =~ ^[0-9a-f]{32}$ ]] || exit 1
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "ALTER DATABASE $2 SET arran.restore_token = '$ARRAN_DELETION_RESTORE_TOKEN'"
if [[ $use_job = true ]]; then
  db_id=$(dc ps -q db)
  [[ $db_id =~ ^[0-9a-f]{12,64}$ ]] || exit 1
  address=$(docker inspect --format '{{(index .NetworkSettings.Networks "arran-production_backend").IPAddress}}' "$db_id")
  python3 -I ./deletion_job.py replay "$2" "$address" >/dev/null
else
  ./account-deletion replay "$2"
fi
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "ALTER DATABASE $2 RESET arran.restore_token; ALTER DATABASE $2 SET arran.recovery_candidate_id = '$ARRAN_DELETION_RESTORE_TOKEN'"
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U arran_migrator -d "$2" < grant-runtime.sql
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U arran_migrator -d "$2" -c 'SELECT version, applied_at FROM schema_migrations ORDER BY version'
dc exec -T db psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres -c "DO \$guard\$ BEGIN IF has_database_privilege('arran_runtime', '$2', 'CONNECT') THEN RAISE EXCEPTION 'runtime gained database CONNECT'; END IF; END \$guard\$"
echo "Restored into $2 with runtime CONNECT denied. Production connection has NOT changed."
