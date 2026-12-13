#!/bin/bash
# Production only. The API never receives AWS credentials or maintenance access.
set -euo pipefail
. "$(dirname "$0")/common.sh"
. ./release-state.sh
[[ $# = 1 && ( $1 = batch || $1 = recover || $1 = probe ) ]] || exit 1
if [[ $1 != probe ]]; then
  # A minute probe may be finishing at the midnight boundary.
  exec 8>state/release.lock
  flock -w 120 8
else
  release_lock
fi
for marker in pending-release restore-cutover-blocked; do
  [[ ! -e state/$marker && ! -L state/$marker ]] || exit 1
done
if [[ $1 = recover ]]; then
  [[ -f state/deletion-blocked && ! -L state/deletion-blocked ]] || exit 1
else
  [[ ! -e state/deletion-blocked && ! -L state/deletion-blocked ]] || exit 1
fi
[[ -s state/applied-release && ${WITHDRAWAL_BATCH_ENABLED:-false} = false ]] || exit 1
sql() { dc exec -T db psql -XAtq -v ON_ERROR_STOP=1 -U postgres -d "$1" -c "$2"; }
invalidate() {
  [[ $(sql arran "UPDATE withdrawal_batch_health SET checked_at='epoch' WHERE singleton RETURNING 1") = 1 ]] || exit 1
}
# Verify that the checkpoint matches the connected DB. Do not put credentials
# or owner IDs in a process argument, the API container or the service log.
matches_db() {
  [[ $1 =~ ^[0-9a-f]{32}\ [0-9]+$ ]] || return 1
  [[ $(sql arran "SELECT ledger_id||' '||applied_count FROM account_deletion_binding WHERE singleton") = "$1" ]] || exit 1
}
check_external_work() {
  [[ $(sql arran "SELECT NOT EXISTS (SELECT FROM ai_consent_inflight)
  AND NOT EXISTS (SELECT FROM admin_notifications WHERE status='sending' OR withdrawal_uncertain)
  AND NOT EXISTS (SELECT FROM ai_usage_operations WHERE usage_id IS NULL AND no_usage_reason IS NULL)") = t ]] || exit 1
}
active() { systemctl is-active --quiet "$1"; }
check_timers() {
  for unit in arran-withdrawal{,-health}.{timer,service}; do
    state=$(systemctl show "$unit" --property=ActiveState --value)
    [[ $state = inactive ]] || return 1
  done
  active arran-deletion.timer
  active arran-deletion-health.timer
}
if [[ $1 = probe ]]; then
  # Revoke readiness immediately when the scheduler/provider cannot be verified.
  trap 'invalidate || true' EXIT
  # Preserve committed requests even if the app never checks again, or a
  # previous run has deferred while waiting for an independent receipt.
  python3 -I ./deletion_job.py preserve arran '' >/dev/null
  active arran-admission.socket
  check_timers
  [[ $(systemctl show arran-deletion.service --property=ActiveState --value) = inactive ]] || exit 1
  [[ $(systemctl show arran-deletion.service --property=Result --value) = success ]] || exit 1
  [[ -f state/deletion-last-success && ! -L state/deletion-last-success ]] || exit 1
  cmp -s state/applied-release state/deletion-last-success
  [[ $(TZ=Asia/Tokyo date -r state/deletion-last-success +%F) = "$(TZ=Asia/Tokyo date +%F)" ]] || exit 1
  verified=$(python3 -I ./deletion_job.py probe arran '')
  matches_db "$verified"
  check_external_work
  [[ $(sql arran "UPDATE withdrawal_batch_health SET checked_at=clock_timestamp() WHERE singleton
    AND NOT EXISTS (SELECT FROM withdrawal_requests WHERE deletion_requested AND completed_at IS NULL
      AND requested_at < date_trunc('day',CURRENT_TIMESTAMP,'Asia/Tokyo'))
    AND NOT has_column_privilege('arran_runtime','withdrawal_batch_health','checked_at','UPDATE')
    RETURNING 1") = 1 ]] || exit 1
  trap - EXIT
  exit 0
fi

invalidate
check_timers
db_id=$(dc ps -q db)
if [[ $1 = recover ]]; then
  # Keep the interlock and both containers offline. No permission to create
  # a replacement, switch DB, or trust the current journal automatically.
  api_id=$(dc ps --all -q api)
  caddy_id=$(dc ps --all -q caddy)
else
  python3 -I ./deletion_job.py preserve arran '' >/dev/null
  verified=$(python3 -I ./deletion_job.py probe arran '')
  matches_db "$verified"
  api_id=$(dc ps -q api)
  caddy_id=$(dc ps -q caddy)
fi
[[ $db_id =~ ^[0-9a-f]{12,64}$ && $api_id =~ ^[0-9a-f]{12,64}$ && $caddy_id =~ ^[0-9a-f]{12,64}$ ]] || exit 1
[[ $(docker inspect --format '{{.Image}}' "$api_id") = "$(docker image inspect --format '{{.Id}}' "$API_IMAGE")" ]] || exit 1
grep -Fxq "API_IMAGE=$API_IMAGE" state/applied-release
db_key=$(sql arran "SELECT system_identifier||':'||(SELECT oid FROM pg_database WHERE datname=current_database())||':'||ledger_id FROM pg_control_system(),account_deletion_binding WHERE singleton")
[[ $db_key =~ ^[0-9]+:[0-9]+:[0-9a-f]{32}$ ]] || exit 1
identity="$db_key $db_id $api_id $caddy_id $(sha256sum state/applied-release)"
if [[ $1 = recover ]]; then
  [[ $(sed -n '2p' state/deletion-blocked) = "$identity" ]] || exit 1
else
  # Do not start downtime when any user already has unresolved work.
  check_external_work
fi
# A host reboot after the interlock must never auto-publish the old API.
docker update --restart=no "$api_id" "$caddy_id" >/dev/null
for id in "$api_id" "$caddy_id"; do
  [[ $(docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "$id") = no ]] || exit 1
done
# Establish the durable interlock before any downtime. A failed run cannot
# be undone by an unrelated deployment or a timer retry.
if [[ $1 = batch ]]; then
  incident=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  [[ $incident =~ ^[a-f0-9]{32}$ ]] || exit 1
  ( set -C; printf '%s\n%s\n' "$incident" "$identity" > state/deletion-blocked )
  sync -f state
fi
fail_closed() {
  echo 'Account deletion incomplete. Keep the API offline and reconcile.' >&2
  dc stop -t 90 caddy api || true
  sql postgres 'REVOKE CONNECT ON DATABASE arran FROM PUBLIC,arran_runtime' || true
}
trap fail_closed EXIT
exec 9>state/admission.lock
flock -w 30 9
dc stop -t 45 caddy
dc stop -t 90 api
if [[ $1 = batch ]]; then
  [[ $(docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}' "$api_id") = 'exited 0 false' ]] || exit 1
else
  # A killed container retains exit 137 until restart. Never start it to
  # clear that status: the recovery helper binds the reviewed stop to its ID,
  # exit code, OOM flag and finish time, after the DB and network checks.
  [[ $(docker inspect --format '{{.State.Status}} {{.State.Running}} {{.State.Pid}}' "$api_id") = 'exited false 0' ]] || exit 1
fi
sql postgres 'REVOKE CONNECT ON DATABASE arran FROM PUBLIC,arran_runtime'
# Reject other live containers, including one-off migrators or workers on
# the internal DB network. The Go command also checks all database sessions
# and prepared transactions, twice, under its own table locks.
[[ $(docker ps --no-trunc --filter label=com.docker.compose.project=arran-production -q) = "$db_id" ]] || exit 1
[[ $(docker network inspect --format '{{range $id, $c := .Containers}}{{$id}}{{end}}' arran-production_backend) = "$db_id" ]] || exit 1
address=$(docker inspect --format '{{(index .NetworkSettings.Networks "arran-production_backend").IPAddress}}' "$db_id")
[[ $(sql postgres "SELECT NOT has_database_privilege('arran_runtime','arran','CONNECT')
  AND NOT EXISTS (SELECT FROM pg_stat_activity WHERE datname='arran')
  AND NOT EXISTS (SELECT FROM pg_prepared_xacts WHERE database='arran')") = t ]] || exit 1
check_external_work
committed=$(python3 -I ./deletion_job.py "$1" arran "$address")
matches_db "$committed"
if [[ $1 = batch ]]; then
  [[ $(sql arran "SELECT NOT EXISTS (SELECT FROM withdrawal_requests WHERE deletion_requested
  AND completed_at IS NULL AND requested_at < date_trunc('day',CURRENT_TIMESTAMP,'Asia/Tokyo'))") = t ]] || exit 1
fi
sql postgres 'GRANT CONNECT ON DATABASE arran TO arran_runtime'
[[ $(sql postgres "SELECT has_database_privilege('arran_runtime','arran','CONNECT')") = t ]] || exit 1
docker start "$api_id" >/dev/null
for _ in {1..45}; do
  [[ $(docker inspect --format '{{.State.Health.Status}}' "$api_id") != healthy ]] || break
  sleep 1
done
[[ $(docker inspect --format '{{.State.Health.Status}}' "$api_id") = healthy ]] || exit 1
docker start "$caddy_id" >/dev/null
curl --fail --silent --show-error --max-time 10 --retry 3 --retry-connrefused "https://$DOMAIN/health" >/dev/null
if [[ $1 = batch ]]; then
  atomic_copy state/applied-release state/deletion-last-success
else
  # Recovery only replays the independently approved prefix. An interrupted
  # later chunk still needs the next normal run before reopening intake.
  rm -f state/deletion-last-success
fi
rm state/deletion-blocked
sync -f state
trap - EXIT
docker update --restart=unless-stopped "$api_id" "$caddy_id" >/dev/null
