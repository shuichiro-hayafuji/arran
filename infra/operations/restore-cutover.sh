#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo 'Cutover request not recorded: run as root.' >&2; exit 1; }
. ./release-state.sh
exec 8>state/release.lock
flock -n 8 || { echo 'Cutover request not recorded: release or backup is running; retry after it completes.' >&2; exit 1; }
# Record the interlock before trying any shutdown, even if configuration or
# the Docker daemon is unavailable. Never accept a symlink as that record.
if [ -L state/restore-cutover-blocked ]; then
  echo 'Invalid deployment stop record; shutdown and cutover not attempted.' >&2
  exit 1
fi
if [ ! -e state/restore-cutover-blocked ]; then
  ( set -o noclobber; printf '%s\n' 'restore cutover blocked: reconciliation unavailable' > state/restore-cutover-blocked )
fi
if [ ! -f state/restore-cutover-blocked ]; then
  echo 'Invalid deployment stop record; shutdown and cutover not attempted.' >&2
  exit 1
fi

# Disable persistent timers first. A failed or unobservable unit is never
# evidence of quiescence, but continue attempting the remaining shutdowns.
stopped=true
for unit in arran-withdrawal.timer arran-withdrawal-health.timer arran-deletion.timer arran-deletion-health.timer; do
  load=$(timeout 10s systemctl show "$unit" --property=LoadState --value) || { stopped=false; load=unknown; }
  if [ "$load" != not-found ]; then
    timeout 30s systemctl disable --now "$unit" || stopped=false
    enabled=$(timeout 10s systemctl show "$unit" --property=UnitFileState --value) || { stopped=false; enabled=unknown; }
    [[ "$enabled" = disabled || "$enabled" = masked ]] || stopped=false
  fi
  [[ "$load" = loaded || "$load" = not-found ]] || stopped=false
  if [ "$load" != not-found ]; then
    timeout 30s systemctl stop "$unit" || stopped=false
  fi
  active=$(timeout 10s systemctl show "$unit" --property=ActiveState --value) || { stopped=false; continue; }
  [ "$active" = inactive ] || stopped=false
done
for unit in arran-withdrawal.service arran-withdrawal-health.service arran-deletion.service arran-deletion-health.service; do
  load=$(timeout 10s systemctl show "$unit" --property=LoadState --value) || { stopped=false; load=unknown; }
  if [ "$load" != not-found ]; then
    timeout 30s systemctl stop "$unit" || stopped=false
  fi
  [[ "$load" = loaded || "$load" = not-found ]] || stopped=false
  active=$(timeout 10s systemctl show "$unit" --property=ActiveState --value) || { stopped=false; continue; }
  [ "$active" = inactive ] || stopped=false
done

# Address the local system daemon and the actual Compose project explicitly;
# do not source deploy.env (which might be missing or point to another project).
# Only known application containers are stopped; the database is preserved.
list_containers() {
  timeout 20s env -u DOCKER_CONTEXT -u DOCKER_HOST docker --host unix:///var/run/docker.sock ps -a \
    --format '{{.ID}}|{{.Label "com.docker.compose.project"}}|{{.Label "com.docker.compose.service"}}|{{.Label "com.docker.compose.project.working_dir"}}|{{.Label "com.docker.compose.project.config_files"}}|{{.State}}'
}
operations_dir=$(pwd -P)
is_related_project() {
  local workdir=$1 configs=$2 canonical file
  local -a config_paths
  if [ -n "$workdir" ]; then
    canonical=$(cd -- "$workdir" 2>/dev/null && pwd -P) || return 2
    [ "$canonical" = "$operations_dir" ] && return 0
  fi
  IFS=',' read -r -a config_paths <<< "$configs"
  for file in "${config_paths[@]}"; do
    [ -n "$file" ] || continue
    [ -e "$file" ] || return 2
    [ "$file" -ef "$operations_dir/compose.yaml" ] && return 0
  done
  return 1
}
containers=$(list_containers) || { containers=''; stopped=false; }
for target in caddy api migrate; do
  while IFS='|' read -r id project service workdir configs state extra; do
    [ -n "${id:-}" ] || continue
    if [[ ! "$id" =~ ^[0-9a-f]{12,64}$ || -n "${extra:-}" ]]; then stopped=false; continue; fi
    [ "$project" = arran-production ] || continue
    case "$service" in db|caddy|api|migrate) ;; *) stopped=false; continue ;; esac
    [ "$service" = "$target" ] || continue
    timeout 45s env -u DOCKER_CONTEXT -u DOCKER_HOST docker --host unix:///var/run/docker.sock stop --time 30 "$id" >/dev/null || stopped=false
  done <<< "$containers"
done
containers=$(list_containers) || { containers=''; stopped=false; }
while IFS='|' read -r id project service workdir configs state extra; do
  [ -n "${id:-}" ] || continue
  if [[ ! "$id" =~ ^[0-9a-f]{12,64}$ || -n "${extra:-}" ]]; then stopped=false; continue; fi
  if [ "$project" != arran-production ]; then
    if [ -z "$project" ] || [ -z "$service" ] || [ -z "$workdir" ] || [ -z "$configs" ]; then
      [[ "$state" = exited || "$state" = created ]] || stopped=false
      continue
    fi
    if is_related_project "$workdir" "$configs"; then
      stopped=false
    else
      result=$?
      [ "$result" = 1 ] || stopped=false
    fi
    continue
  fi
  case "$service" in
    db) continue ;;
    caddy|api|migrate) [[ "$state" = exited || "$state" = created ]] || stopped=false ;;
    *) stopped=false ;;
  esac
done <<< "$containers"

echo 'Restore cutover refused: independent reconciliation unavailable.' >&2
if [ "$stopped" = true ]; then
  echo 'Local shutdown was requested; external processing and other hosts are not verified.' >&2
else
  echo 'Local shutdown is incomplete or unverified; keep the deployment stop and investigate.' >&2
fi
exit 1
