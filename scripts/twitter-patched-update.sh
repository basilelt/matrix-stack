#!/usr/bin/env bash
# Rebuilds mautrix-twitter from the head of upstream main with bridges/twitter/patches/*.patch
# applied, switches the bridge to it, and reports every outcome on infra-notify.
# Main, not releases: X Chat fixes and Matrix sticker sending landed after v0.2609.0.
set -euo pipefail

cd /opt/matrix-stack
# shellcheck disable=SC1091
source .env

REPO=https://github.com/mautrix/twitter.git
IMAGE=mautrix-twitter-patched
SERVICE=mautrix-twitter
CONTAINER=matrix-stack-mautrix-twitter-1
STATE=/var/lib/twitter-patched-update
mkdir -p "$STATE"

notify() {
  curl -fsS -m 10 -X POST "http://127.0.0.1:8095/notify" \
    -H "Authorization: Bearer ${CLAUDE_NOTIFY_WEBHOOK_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "$(jq -nc --arg m "$1" '{event:"notification",host:"twitter-bridge",message:$m}')" >/dev/null || true
}

sha=$(git ls-remote "$REPO" refs/heads/main | cut -f1)
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "unexpected main sha '$sha'"; exit 1; }
tag=${sha:0:12}

current=$(grep -oE "image: [^ ]*mautrix[/-]twitter[^ ]*" docker-compose.yml | head -1 | cut -d' ' -f2)
if [[ "$current" == "$IMAGE:$tag" && "${1:-}" != "--force" ]]; then
  echo "already on $IMAGE:$tag"
  exit 0
fi
[[ -f "$STATE/failed-$tag" && "${1:-}" != "--force" ]] && { echo "$tag already failed, waiting for a newer commit or --force"; exit 0; }

fail() {
  echo "$1"
  touch "$STATE/failed-$tag"
  notify "⚠️ mautrix-twitter main $tag was NOT installed: $1. Still running $current."
  exit 1
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git clone -q "$REPO" "$work/src" || fail "clone failed"
git -C "$work/src" checkout -q "$sha"

for p in bridges/twitter/patches/*.patch; do
  patch -d "$work/src" -p1 --dry-run -s < "$p" >/dev/null 2>&1 || fail "patch $(basename "$p") no longer applies"
  patch -d "$work/src" -p1 -s < "$p"
done

docker build -q -t "$IMAGE:$tag" "$work/src" >/dev/null 2>"$work/build.log" || fail "build failed ($(tail -c 300 "$work/build.log" | tr '\n' ' '))"

mkdir -p /root/backups
dump="/root/backups/synapse_twitter-pre-$tag.dump"
docker exec matrix-stack-postgres-1 pg_dump -U synapse -Fc synapse_twitter > "$dump" || fail "database dump failed"
find /root/backups -name 'synapse_twitter-pre-*.dump' -mtime +14 -delete

wait_healthy() {
  local status=missing
  for _ in $(seq 1 24); do
    sleep 5
    status=$(docker inspect -f '{{.State.Health.Status}}' "$CONTAINER" 2>/dev/null || echo missing)
    [[ "$status" == healthy ]] && return 0
  done
  return 1
}

cp docker-compose.yml "$STATE/docker-compose.yml.before-$tag"
sed -i -E "s#image: [^ ]*mautrix[/-]twitter[^ ]*#image: $IMAGE:$tag#" docker-compose.yml
COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps "$SERVICE" >/dev/null 2>&1

if ! wait_healthy; then
  cp "$STATE/docker-compose.yml.before-$tag" docker-compose.yml
  COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps "$SERVICE" >/dev/null 2>&1
  if wait_healthy; then
    fail "patched $tag did not become healthy, rolled back"
  fi
  fail "patched $tag did not become healthy and the rollback is unhealthy too: the new build may have migrated the database, restore $dump"
fi

rm -f "$STATE"/failed-*
docker image ls --format '{{.Repository}}:{{.Tag}}' "$IMAGE" | grep -vx "$IMAGE:$tag" | xargs -r docker image rm >/dev/null 2>&1 || true
docker image prune -f --filter "label!=keep" >/dev/null 2>&1 || true
echo "switched to $IMAGE:$tag"
notify "✅ mautrix-twitter updated to main $tag with the link-preview patch (https://github.com/mautrix/twitter/commit/$sha). Was: $current. Reconcile the compose tag into the repo."
