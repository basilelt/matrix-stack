#!/usr/bin/env bash
# Rebuilds Sygnal from the latest upstream release with sygnal/patched/Dockerfile (forwards zero
# unread counts), switches the gateway to it, and reports every outcome on infra-notify.
set -euo pipefail

cd /opt/matrix-stack
# shellcheck disable=SC1091
source .env

IMAGE=sygnal-patched
STATE=/var/lib/sygnal-patched-update
mkdir -p "$STATE"

notify() {
  curl -fsS -m 10 -X POST "http://127.0.0.1:8095/notify" \
    -H "Authorization: Bearer ${CLAUDE_NOTIFY_WEBHOOK_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "$(jq -nc --arg m "$1" '{event:"notification",host:"sygnal",message:$m}')" >/dev/null || true
}

# GitHub releases stopped at v0.15.1; the Docker Hub version tags are the real release feed.
tag=$(curl -fsS -m 20 "https://hub.docker.com/v2/repositories/matrixdotorg/sygnal/tags?page_size=100" \
  | jq -r '.results[].name' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1)
[[ -n "$tag" ]] || { echo "no version tag found on Docker Hub"; exit 1; }
url="https://hub.docker.com/r/matrixdotorg/sygnal/tags?name=$tag"

current=$(grep -oE "image: [^ ]*sygnal[^ ]*" docker-compose.yml | head -1 | cut -d' ' -f2)
current_tag=${current##*:}
if [[ "$(printf '%s\n%s\n' "$current_tag" "$tag" | sort -V | tail -1)" != "$tag" ]]; then
  echo "refusing to downgrade from $current_tag to $tag"
  exit 0
fi
if [[ "$current" == "$IMAGE:$tag" && "${1:-}" != "--force" ]]; then
  echo "already on $IMAGE:$tag"
  exit 0
fi
[[ -f "$STATE/failed-$tag" && "${1:-}" != "--force" ]] && { echo "$tag already failed, waiting for a newer release or --force"; exit 0; }

fail() {
  echo "$1"
  touch "$STATE/failed-$tag"
  notify "⚠️ Sygnal $tag is out ($url) but was NOT installed: $1. Still running $current."
  exit 1
}

log=$(mktemp)
trap 'rm -f "$log"' EXIT
docker build -q --pull --build-arg "SYGNAL_TAG=$tag" -t "$IMAGE:$tag" sygnal/patched >/dev/null 2>"$log" \
  || fail "build failed, the patch probably no longer applies ($(tail -c 300 "$log" | tr '\n' ' '))"

cp docker-compose.yml "$STATE/docker-compose.yml.before-$tag"
sed -i -E "s#image: [^ ]*sygnal[^ ]*#image: $IMAGE:$tag#" docker-compose.yml
COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps sygnal >/dev/null 2>&1

for _ in $(seq 1 24); do
  sleep 5
  status=$(docker inspect -f '{{.State.Health.Status}}' matrix-stack-sygnal-1 2>/dev/null || echo missing)
  [[ "$status" == healthy ]] && break
done
if [[ "$status" != healthy ]]; then
  cp "$STATE/docker-compose.yml.before-$tag" docker-compose.yml
  COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps sygnal >/dev/null 2>&1
  fail "patched $tag did not become healthy, rolled back"
fi

rm -f "$STATE"/failed-*
echo "switched to $IMAGE:$tag"
[[ "$current" == "$IMAGE:$tag" ]] || notify "✅ Sygnal updated to $tag with the zero-count patch ($url). Was: $current. Reconcile the compose tag into the repo."
