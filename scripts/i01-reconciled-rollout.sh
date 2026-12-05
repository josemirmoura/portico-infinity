#!/usr/bin/env bash
# Operator-only rollout of the reconciled I01 candidate. Do not run via MCP.
set -Eeuo pipefail
umask 077
BASE=/srv/portico-infinity
TARGET=bbb97101885e9143f68e75e9a04c7619123eff77
PREVIOUS=aee4aed568ab2d7d286a824d8658105a7e5de188
B=portico-infinity-broker-1
G=portico-infinity-gateway-1
P="$BASE/config/policy.yaml"
[[ ${1:-} == --apply && $EUID == 0 && $(hostname -s) == srv-ia ]]
cd "$BASE"
[[ $(stat -c %u "$BASE") == 0 && ! -L "$BASE" && ! -L "$P" ]]
C=(docker compose -p portico-infinity -f compose.yaml -f compose.infinity-auth.remote.yaml)
CB=("${C[@]}" -f compose.infinity-home-opt.yaml)
"${C[@]}" config --quiet
"${CB[@]}" config --quiet
git fetch origin main
git merge-base --is-ancestor "$TARGET" origin/main
git diff --quiet "$PREVIOUS" "$TARGET" -- internal/state/
[[ $(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$B") == "$PREVIOUS" ]]
for name in "$B" "$G"; do
  [[ $(docker inspect -f '{{.State.Health.Status}}' "$name") == healthy ]]
done
docker inspect -f '{{json .Config.Env}}' "$B" | python3 -c 'import json,sys; d=dict(x.split("=",1) for x in json.load(sys.stdin)); assert set(json.loads(d["VPS_AGENT_PHYSICAL_SCOPE_ROOTS"]))=={"/home","/opt"} and d["VPS_AGENT_WHOLE_HOST"]=="0"'
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
BACKUP="/var/backups/portico-infinity/i01-reconciled-$STAMP"
mkdir -p -m 700 "$BACKUP"
BUILD=$(mktemp -d)
PROBE="portico-i01-preflight-$STAMP"
cleanup() {
  docker rm -f "$PROBE" >/dev/null 2>&1 || true
  rm -rf -- "$BUILD"
}
trap cleanup EXIT
OLD_B=$(docker inspect -f '{{.Image}}' "$B")
OLD_G=$(docker inspect -f '{{.Image}}' "$G")
TAG_B=$(docker inspect -f '{{.Config.Image}}' "$B")
TAG_G=$(docker inspect -f '{{.Config.Image}}' "$G")
[[ "$TAG_B" != "$TAG_G" ]]
NEW_B="portico-i01-broker:$STAMP"
NEW_G="portico-i01-gateway:$STAMP"
git archive "$TARGET" | tar -x -C "$BUILD"
docker build --label "org.opencontainers.image.revision=$TARGET" --target broker -t "$NEW_B" "$BUILD"
docker build --label "org.opencontainers.image.revision=$TARGET" --target gateway -t "$NEW_G" "$BUILD"
cp -a "$P" "$BACKUP/policy.yaml"
python3 - "$P" "$BACKUP/candidate-policy.yaml" <<'PY'
import sys,yaml
p=yaml.safe_load(open(sys.argv[1]))
assert p["mode"]=="scoped" and not p["features"]["full_mode_enabled"]
assert set(p["filesystem"]["read"])==set(p["filesystem"]["write"])=={"/home","/opt"}
assert p["network"]["mode"]=="blocked"
p["diagnostics"]=sorted(set(p["diagnostics"]+["system.gpu"]))
for field in ("inspect","manage"):
    p["docker"][field]=[x for x in p["docker"][field] if x!="portico-i01-probe"]
p["services"]["manage"]=[x for x in p["services"]["manage"] if x!="portico-i01-probe.service"]
with open(sys.argv[2],"w") as f: yaml.safe_dump(p,f,sort_keys=False)
PY
echo "=== ISOLATED TWO-ROOT STARTUP PROBE ==="
# No host filesystem mounts other than candidate policy; no host devices,
# no production SQLite state, no host namespace or network.
docker run -d --name "$PROBE" --network none   --tmpfs /host/home --tmpfs /host/opt --tmpfs /run/vps-agent --tmpfs /var/lib/vps-agent   --mount "type=bind,src=$BACKUP/candidate-policy.yaml,dst=/etc/vps-agent/policy.yaml,readonly"   -e VPS_AGENT_HOST_ROOT=/host   -e VPS_AGENT_PHYSICAL_SCOPE_ROOT=/opt   -e 'VPS_AGENT_PHYSICAL_SCOPE_ROOTS=["/home","/opt"]'   -e VPS_AGENT_WHOLE_HOST=0   -e VPS_AGENT_ADMIN_TOKEN="$(python3 -c 'import secrets;print(secrets.token_hex(32))')"   "$NEW_B" >/dev/null
probe_ok=0
for i in $(seq 1 20); do
  if docker exec "$PROBE" /usr/local/bin/vps-agent audit-status --socket /run/vps-agent/broker.sock >"$BACKUP/preflight-audit.json" 2>/dev/null; then
    probe_ok=1; break
  fi
  sleep 1
done
docker logs "$PROBE" >"$BACKUP/preflight.log" 2>&1
[[ $probe_ok == 1 ]] || { echo "PREFLIGHT FAILED: $BACKUP/preflight.log"; exit 1; }
docker rm -f "$PROBE" >/dev/null
docker tag "$OLD_B" "portico-i01-rollback-broker:$STAMP"
docker tag "$OLD_G" "portico-i01-rollback-gateway:$STAMP"
printf '%s\n' "$OLD_B" "$OLD_G" "$TAG_B" "$TAG_G" >"$BACKUP/previous-images.txt"
for svc in zitadel-api zitadel-login zitadel-postgres; do
  docker inspect -f '{{.Id}}' "portico-infinity-$svc-1" >"$BACKUP/$svc.id"
done
rollback() {
  rc=$1 line=$2
  trap - ERR
  set +e
  echo "ROLLBACK: exit=$rc line=$line; diagnostics=$BACKUP"
  docker logs --tail 150 "$B" >"$BACKUP/failed-broker.log" 2>&1
  docker logs --tail 150 "$G" >"$BACKUP/failed-gateway.log" 2>&1
  docker inspect -f '{{json .State.Health}}' "$B" >"$BACKUP/failed-broker-health.json"
  docker inspect -f '{{json .State.Health}}' "$G" >"$BACKUP/failed-gateway-health.json"
  "${C[@]}" stop gateway
  "${CB[@]}" stop broker
  cat "$BACKUP/policy.yaml" > "$P"
  docker tag "$OLD_B" "$TAG_B"
  docker tag "$OLD_G" "$TAG_G"
  "${CB[@]}" up -d --no-deps --no-build --pull never --force-recreate broker
  "${C[@]}" up -d --no-deps --no-build --pull never --force-recreate gateway
  exit "$rc"
}
trap 'rollback $? $LINENO' ERR
"${C[@]}" stop gateway
python3 - <<'PY'
import sqlite3
db=sqlite3.connect("file:/srv/portico-infinity/state/state.db?mode=ro",uri=True)
assert db.execute("SELECT count(*) FROM jobs WHERE state IN ('starting','running','active','activating','reloading','deactivating','cancelling')").fetchone()[0]==0,"active jobs"
PY
"${CB[@]}" stop broker
tar -czf "$BACKUP/runtime.tar.gz" .env config state compose.yaml compose.infinity-auth.remote.yaml compose.infinity-home-opt.yaml
tar -tzf "$BACKUP/runtime.tar.gz" >/dev/null
(cd "$BACKUP"; sha256sum runtime.tar.gz >runtime.sha256; sha256sum -c runtime.sha256)
cat "$BACKUP/candidate-policy.yaml" > "$P"
docker tag "$NEW_B" "$TAG_B"
docker tag "$NEW_G" "$TAG_G"
"${CB[@]}" up -d --no-deps --no-build --pull never --force-recreate broker
"${C[@]}" up -d --no-deps --no-build --pull never --force-recreate gateway
healthy=0
for i in $(seq 1 60); do
  if [[ $(docker inspect -f '{{.State.Health.Status}}' "$B") == healthy && $(docker inspect -f '{{.State.Health.Status}}' "$G") == healthy ]]; then
    healthy=1; break
  fi
  sleep 2
done
test "$healthy" -eq 1
test "$(docker inspect -f '{{.Image}}' "$B")" = "$(docker image inspect -f '{{.Id}}' "$NEW_B")"
test "$(docker inspect -f '{{.Image}}' "$G")" = "$(docker image inspect -f '{{.Id}}' "$NEW_G")"
for svc in zitadel-api zitadel-login zitadel-postgres; do
  test "$(docker inspect -f '{{.Id}}' "portico-infinity-$svc-1")" = "$(cat "$BACKUP/$svc.id")"
done
docker exec "$B" /usr/local/bin/vps-agent audit-status --socket /run/vps-agent/broker.sock
printf '%s\n' "$TARGET" >"$BACKUP/deployed-sha.txt"
trap - ERR
# Clean only the known disposable test container and service.
if docker inspect portico-i01-probe >/dev/null 2>&1; then
  test "$(docker inspect -f '{{.Id}}' portico-i01-probe)" = 0b0169f124124e47040098e6919abf46dca1e9c691564749370c13e4c246eb4e
  test "$(docker inspect -f '{{.State.Running}}' portico-i01-probe)" = false
  docker rm portico-i01-probe
fi
if [[ -f /run/systemd/system/portico-i01-probe.service ]]; then
  grep -Fxq 'Description=Portico I01 administrative test' /run/systemd/system/portico-i01-probe.service
  systemctl stop portico-i01-probe.service
  rm /run/systemd/system/portico-i01-probe.service
  systemctl daemon-reload
fi
echo "I01_ROLLOUT_OK SHA=$TARGET BACKUP=$BACKUP"
