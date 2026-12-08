#!/usr/bin/env bash
# Local-only test rig for the instance event stream prototype.
# Builds hypeman, starts it on 127.0.0.1:4973, starts Redis on 127.0.0.1:6379,
# and pulls the nginx:alpine test image.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=${WORK:-$HOME/standby-test}
mkdir -p "$WORK/data"

command -v mkfs.erofs >/dev/null || { sudo apt-get update -qq; sudo apt-get install -y -qq erofs-utils jq; }
[ -x "$ROOT/bin/hypeman" ] || (cd "$ROOT" && make build-linux)

docker ps --format '{{.Names}}' | grep -qx redis-test ||
  docker run -d --name redis-test -p 127.0.0.1:6379:6379 redis:7-alpine >/dev/null

if [ ! -f "$WORK/config.yaml" ]; then
  SECRET=$(head -c 24 /dev/urandom | base64 | tr -d '/+=')
  cat >"$WORK/config.yaml" <<EOF
jwt_secret: "$SECRET"
data_dir: $WORK/data
listen_address: 127.0.0.1
port: 4973
network:
  uplink_interface: eth0
caddy:
  listen_address: 127.0.0.1
logging:
  level: info
EOF
  chmod 600 "$WORK/config.yaml"
fi

if ! ss -ltn | grep -q 127.0.0.1:4973; then
  tmux new -d -s hm "sudo -E env CONFIG_PATH=$WORK/config.yaml $ROOT/bin/hypeman > $WORK/hypeman.log 2>&1"
  for _ in $(seq 1 30); do ss -ltn | grep -q 127.0.0.1:4973 && break; sleep 1; done
fi

(cd "$ROOT" && CONFIG_PATH=$WORK/config.yaml go run ./cmd/gen-jwt -user-id test-user 2>/dev/null | tail -1) >"$WORK/token"
chmod 600 "$WORK/token"

H="Authorization: Bearer $(cat "$WORK/token")"
B=http://127.0.0.1:4973
curl -s -m 20 -X POST -H "$H" -H 'Content-Type: application/json' $B/images \
  -d '{"name":"docker.io/library/nginx:alpine"}' >/dev/null
for _ in $(seq 1 40); do
  S=$(curl -s -m5 -H "$H" $B/images | jq -r '.[0].status')
  [ "$S" = ready ] && { echo "rig ready"; exit 0; }
  [ "$S" = failed ] && { curl -s -H "$H" $B/images | jq -r '.[0].error'; exit 1; }
  sleep 3
done
echo "image not ready after 120s: $S"; exit 1
