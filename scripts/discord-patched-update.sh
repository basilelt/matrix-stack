#!/usr/bin/env bash
# Rebuilds mautrix-discord from the latest upstream release with bridges/discord/patches/*.patch
# applied, switches the bridge to it, and reports every outcome on infra-notify.
set -euo pipefail

cd /opt/matrix-stack
# shellcheck disable=SC1091
source .env

REPO=mautrix/discord
IMAGE=mautrix-discord-patched
STATE=/var/lib/discord-patched-update
mkdir -p "$STATE"

notify() {
  curl -fsS -m 10 -X POST "http://127.0.0.1:8095/notify" \
    -H "Authorization: Bearer ${CLAUDE_NOTIFY_WEBHOOK_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "$(jq -nc --arg m "$1" '{event:"notification",host:"discord-bridge",message:$m}')" >/dev/null || true
}

release=$(curl -fsS -m 20 "https://api.github.com/repos/$REPO/releases/latest")
tag=$(jq -r .tag_name <<<"$release")
url=$(jq -r .html_url <<<"$release")
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "unexpected tag '$tag'"; exit 1; }

current=$(grep -oE "image: [^ ]*mautrix[/-]discord[^ ]*" docker-compose.yml | head -1 | cut -d' ' -f2)
if [[ "$current" == "$IMAGE:$tag" && "${1:-}" != "--force" ]]; then
  echo "already on $IMAGE:$tag"
  exit 0
fi
[[ -f "$STATE/failed-$tag" && "${1:-}" != "--force" ]] && { echo "$tag already failed, waiting for a newer release or --force"; exit 0; }

fail() {
  echo "$1"
  touch "$STATE/failed-$tag"
  notify "⚠️ mautrix-discord $tag is out ($url) but was NOT installed: $1. Still running $current."
  exit 1
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
commit=$(curl -fsS -m 20 "https://api.github.com/repos/$REPO/commits/$tag" | jq -r .sha)
curl -fsSL -m 120 "https://api.github.com/repos/$REPO/tarball/$tag" | tar xz -C "$work" --strip-components=1

for p in bridges/discord/patches/*.patch; do
  patch -d "$work" -p1 --dry-run -s < "$p" >/dev/null 2>&1 || fail "patch $(basename "$p") no longer applies"
  patch -d "$work" -p1 -s < "$p"
done

sed -i "s#RUN go build -o /usr/bin/mautrix-discord#RUN go build -ldflags \"-X main.Tag=$tag -X main.Commit=$commit -X 'main.BuildTime=$(date -u '+%b %e %Y, %H:%M:%S')'\" -o /usr/bin/mautrix-discord#" "$work/Dockerfile"
docker build -q -t "$IMAGE:$tag" "$work" >/dev/null 2>"$work/build.log" || fail "build failed ($(tail -c 300 "$work/build.log" | tr '\n' ' '))"

mkdir -p /root/backups
docker exec matrix-stack-postgres-1 pg_dump -U synapse -Fc synapse_discord > "/root/backups/synapse_discord-pre-$tag.dump"

cp docker-compose.yml "$STATE/docker-compose.yml.before-$tag"
sed -i -E "s#image: [^ ]*mautrix[/-]discord[^ ]*#image: $IMAGE:$tag#" docker-compose.yml
COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps mautrix-discord >/dev/null 2>&1

for _ in $(seq 1 24); do
  sleep 5
  status=$(docker inspect -f '{{.State.Health.Status}}' matrix-stack-mautrix-discord-1 2>/dev/null || echo missing)
  [[ "$status" == healthy ]] && break
done
if [[ "$status" != healthy ]]; then
  cp "$STATE/docker-compose.yml.before-$tag" docker-compose.yml
  COMPOSE_PROFILES="$(cat .compose-profiles)" docker compose up -d --no-deps mautrix-discord >/dev/null 2>&1
  fail "patched $tag did not become healthy, rolled back"
fi

rm -f "$STATE"/failed-*
docker image prune -f --filter "label!=keep" >/dev/null 2>&1 || true
echo "switched to $IMAGE:$tag"
notify "✅ mautrix-discord updated to $tag with the gif patch ($url). Was: $current. Reconcile the compose tag into the repo."
