#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
HAIRYCHAT_DIR="${HAIRYCHAT_DIR:-$HOME/Documents/Github/perso/hairychat}"
SYN="$HAIRYCHAT_DIR/integration_test/synapse"
NAME="hairy-server-e2e-synapse-$$"
PORT="${PORT:-$(python3 -c 'import socket;s=socket.socket();s.bind(("",0));print(s.getsockname()[1])')}"
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true' EXIT

docker build -q --target test -t hairy-server-test . >/dev/null
docker build -q -t hairy-server-e2e-synapse "$SYN" >/dev/null
docker run -d --name "$NAME" --tmpfs /data \
  -v "$SYN/data/homeserver.yaml":/data/homeserver.yaml:rw \
  -v "$SYN/data/localhost.log.config":/data/localhost.log.config:rw \
  -p "$PORT":80 hairy-server-e2e-synapse >/dev/null
until curl -fs "http://localhost:$PORT/_matrix/client/v3/login" >/dev/null 2>&1; do sleep 2; done
docker run --rm --network host -e HAIRY_E2E_HS="http://localhost:$PORT" hairy-server-test \
  go test -count=1 -v -run TestE2E ./...
