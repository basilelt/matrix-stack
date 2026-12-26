# matrix-stack

Self-hosted Matrix homeserver + bridges on a single Debian 13 LXC, behind Cloudflare Tunnel.

## Prerequisites on the Linux workstation

- SSH key at `~/.ssh/id_rsa` (must have access to `root@YOUR_PROXMOX_IP`)
- `rsync` (`sudo apt install rsync` if missing)

## Proxmox LXC requirements (handled by deploy.sh)

- Debian 13 standard template on local storage (`pveam update && pveam download local debian-13-standard_*`)
- Features: `nesting=1,keyctl=1`

## Quick start

```bash
./deploy.sh          # creates LXC, deploys, pauses for .env edit
# Edit .env on the LXC (see output for instructions)
./deploy.sh resume   # completes setup + configures cloudflared tunnel
```

## Architecture

```
Internet → Cloudflare edge (TLS) → cloudflared LXC → YOUR_LXC_IP:8080 → Caddy → Synapse:8008
                                                                              → MAS:8080 (login/logout/refresh)
```

- No ports exposed to internet — cloudflared tunnel only
- Matrix LXC: `YOUR_LXC_IP` (key-only SSH via `~/.ssh/id_rsa`)
- Domain: `matrix.example.com`
- Auth: delegated to MAS (Matrix Authentication Service), which federates to Authentik — see below

## Matrix Authentication Service (MAS) — Authentik SSO

Set `MAS_ENABLED=true` (+ `MAS_PUBLIC_URL`, `MAS_SYNAPSE_SECRET`, `MAS_AUTHENTIK_CLIENT_ID/SECRET`,
`MAS_UPSTREAM_ULID` in `.env`) to delegate Synapse auth to MAS with Authentik as the upstream OIDC
provider. `render-configs.sh` then:
- Adds `matrix_authentication_service: {enabled, endpoint: http://mas:8080/, secret}` to
  `homeserver.yaml`.
- Renders `mas/config.yaml` from `mas/config.yaml.tmpl` (**skip-if-exists** — see the note in
  `render-configs.sh` §7b: MAS's signing keys/encryption secret live in this file and must NOT be
  regenerated on every render, or every session/token breaks. Generate once:
  `docker run --rm ghcr.io/element-hq/matrix-authentication-service:1.20.0 config generate`,
  paste the `secrets:` block into `mas/config.yaml`, then let the template fill in the rest).
- Routes `/_matrix/client/(v3|r0|unstable)/(login|logout|refresh|login/sso/redirect|login/sso/redirect/[^/]+)`
  to MAS in the Caddyfile (must come *before* the generic `/_matrix/*` → synapse handler), adds the
  `org.matrix.msc2965.authentication` block to the static `/.well-known/matrix/client` responder,
  and adds a second Caddy site block for `MAS_PUBLIC_URL` (public-only, no LAN/HAProxy route needed
  — cloudflared ingress + DNS route only). **When a second site is added, the `:{CADDY_PORT}` site
  needs explicit `{ }` braces** — Caddy can't otherwise tell where one site's directives end and
  the next site's hostname begins; without it, reload fails with
  `unrecognized directive: mas.bb-bbb.com`.
  **`login/sso/redirect` was missing from this list at first (found 2026-07-10)** — Synapse still
  advertises `m.login.sso` (with `delegated_oidc_compatibility: true`) for older clients, and Element
  uses this legacy endpoint for its "Continue with SSO" button rather than the modern MSC2965
  discovery flow. Without it in the regex, the request fell through to Synapse directly, which no
  longer implements it under MAS delegation (`M_UNRECOGNIZED`) — confirmed MAS itself handles the
  path correctly when hit directly, so this was purely a routing gap, not a MAS/Synapse bug.
  **The `mas.bb-bbb.com` site block itself was on the wrong listener (found + fixed same day):** it
  had no port, so with `auto_https off` it defaulted to a listener nothing actually connects to —
  HAProxy/cloudflared both forward to `{CADDY_PORT}` (8080), matching the main site's explicit
  binding, so every `mas.bb-bbb.com` request landed on the main site's catch-all (proxying to
  Synapse) instead. The address must be `http://mas.bb-bbb.com:{CADDY_PORT}` — explicit port so it
  joins the *same* Caddy server as the main site, **and** explicit `http://` scheme so Caddy doesn't
  infer a TLS connection policy for that server just because a real hostname is now part of it (a
  bare `:{CADDY_PORT}` address never triggers this; give it a hostname without a scheme and it does,
  even with `auto_https off` globally — confirmed by inspecting Caddy's own admin API config, which
  showed a `tls_connection_policies` entry appear on the merged server that broke both `mas.` and
  `matrix.` — a regression from the first fix attempt, caught before it reached a real request).
- Adds `mas` to `.compose-profiles` (the `mas` service in `docker-compose.yml` is behind a compose
  profile, dormant unless included).

**Migrating existing users:** `mas-cli syn2mas check`/`migrate` (in the MAS image) imports Synapse's
password users (bcrypt hashes, sessions, devices, tokens) into MAS's database — existing clients
keep working, no forced re-login. Requires `passwords.schemes` to include
`{version: 1, algorithm: bcrypt}` (MAS defaults to argon2id only). Requires Synapse stopped during
the real (non-dry-run) migration. Non-destructive validation first: `mas-cli config check`,
`syn2mas check`, `syn2mas migrate --dry-run` (dry-run truncates its own imported data at the end —
safe to run repeatedly). `mas-cli doctor --config mas/config.yaml` is the single best post-cutover
health check (validates well-known, homeserver reachability, legacy login routing — all in one).

**Gotcha — bots/bridges must talk to Caddy, not Synapse, directly.** Anything that logs in via
`m.login.password` against `http://synapse:8008` directly (bypassing Caddy) breaks once MAS is
enabled — Synapse itself returns 404/`M_UNRECOGNIZED` for `/login` under MAS delegation; only
requests that pass through Caddy's `/_matrix/client/.../login` matcher get proxied to MAS.
`claude-notify-bot` (`config.json.tmpl`) points `homeserver` at
`http://caddy:8080` (not `http://synapse:8008`) for exactly this reason. `setup.sh`'s sticker-room
provisioning (`_stk_admin_token`, `_admin_token`, `_stk_token` — the three `/login` calls around
lines 370/411/447) uses `http://localhost:8080` (Caddy's published port), not `:8008`, for the same
reason. This applies to ANY future component that logs in with a password.

**claude-notify-bot ↔ ops agent (2026-12-23).** With `OPS_AGENT_URL`/`OPS_AGENT_TOKEN` set, the bot
forwards every posted `alert` (with its Matrix event id) to `${OPS_AGENT_URL}/alert`, owns a second
encrypted room "Ops agent" (id in `data/store/agent_room_id`) where `{"event":"agent"}` messages
go, forwards the owner's messages in that room to `/reply`, and accepts `POST /redact
{"event_ids":[...],"reason":"..."}` (same bearer token as `/notify`) for the infra-notify DM only.
See the proxmox-stack repo, `services/ops-agent/`.

**Gotcha — `claude-notify-bot`/`stickers`' `config.json` has NO skip-if-exists guard
in `render-configs.sh`, unlike the bridge configs.** It's unconditionally re-rendered from
`config.json.tmpl` + `.env` on every run. If you ever hand-patch the *live* `config.json` for one of
these (e.g. to migrate to token-based auth) without ALSO pushing the matching updated `.tmpl` to the
live host, the next `render-configs.sh` run — even one triggered for a completely unrelated fix —
will silently regenerate it from the stale template and revert your change. This crash-looped all 3
bots once already (2026-07-10, `KeyError: 'access_token'` after the template stayed on the old
`password` schema while two later Caddy-only re-renders ran). Always push the `.tmpl` in the same
step as any live `config.json` hand-edit for these three.

**Gotcha — googlechat cannot use encryption under MAS.** googlechat (Python bridge) has no MSC4190
support — its e2ee client calls `GET /_matrix/client/v3/login` directly on `synapse:8008` at
startup (to discover login flows) regardless of `encryption.default`, and crash-loops when that
404s under MAS (mirrors element-hq/matrix-authentication-service#3206). Fix: both
`encryption.allow: false` AND `encryption.default: false` in `bridges/googlechat/config.yaml` (allow
alone is not enough — the crash happens during e2ee client init, before default is even consulted).
All other bridges have `msc4190: true` and are unaffected.

**Post-cutover cleanup — DONE (2026-07-11).** `passwords.enabled: false` and
`claims_imports.localpart.on_conflict: fail` are both set (`mas/config.yaml` + `.tmpl`). Password
login is fully off — SSO via Authentik is the only way in. Gated on confirming basile's own SSO
login landed on the existing `@basile` account first (checked via three independent signals: MAS
user record predates the link by ~7 weeks, matching Synapse account age, 783 real joined rooms — not
a fresh duplicate), and on all 3 bots already being on compat tokens (unaffected by passwords being
disabled — verified alive after the MAS restart this required). `m.login.password` now correctly
rejected (`M_UNKNOWN: Invalid login type`). **Break-glass**: this is trivially reversible — edit
`passwords.enabled` back to `true` in the live `mas/config.yaml` and restart the `mas` container; no
data migration happened, so there's nothing to restore from a backup for. If Authentik/MAS itself is
down, though, there is genuinely no local-login fallback anymore (by design, same posture as every
other app in this project once its SSO login was confirmed) — fixing Authentik is the only path back
in until someone with server access reverts this config.

## Operational cheatsheet

| Action | Command |
|--------|---------|
| Tail all logs | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose logs -f"` |
| Tail one service | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose logs -f synapse"` |
| Restart service | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose restart synapse"` |
| Apply .env changes | `ssh root@YOUR_LXC_IP` then: `cd /opt/matrix-stack && ./setup.sh` |
| Force container updates | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose restart wud"` |
| Force OS updates | `ssh root@YOUR_LXC_IP "systemctl start auto-update.service"` |
| Add SSH pubkey | `ssh root@YOUR_LXC_IP "echo 'ssh-ed25519 AAAA...' >> /root/.ssh/authorized_keys"` |
| Backup | `ssh root@YOUR_LXC_IP 'cd /opt/matrix-stack && docker compose exec -T postgres pg_dumpall -U synapse \| gzip > ~/matrix-pg-$(date +%F).sql.gz && tar czf ~/matrix-files-$(date +%F).tgz .env synapse bridges'` (logical dump — crash-consistent; never tar a live `postgres/pg18`) |
| Stop stack | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose down"` |
| Register a new user | `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && ./setup.sh register-user"` |

## Bridge disconnects / re-login

Bridges that use browser session auth (Messenger, Discord) **will be revoked periodically** — this
is inherent, not a misconfiguration. Auto-refresh from the server is intentionally not done:
a Playwright headless sidecar was built and removed because Facebook blocks headless logins from
datacenter IPs, and Discord ToS invalidates user tokens. Re-auth always comes from your real browser.

### Crash loop `FTL Backfill queue is enabled in the config, but the homeserver doesn't support it`

Since bridgev2 v0.2612.0 this check is fatal. The backward backfill queue only works on Beeper, so
`backfill.queue.enabled` must be `false` in every bridge's live `config.yaml` (signal, whatsapp and
telegram had it `true`; fixed 2026-12-17). Forward/catch-up backfill is unaffected.

### Discord — `4004 Authentication failed` / silent no messages

Symptom: `close 4004: Authentication failed` / `Got logged out from Discord due to invalid token`
in logs; bridge appears up but delivers nothing (no gateway activity after the 4004).

**Re-login (preferred — QR, no token handling):**
```text
DM @discordbot:matrix.example.com → send: login-qr
```
Then **Discord phone app → Settings → Scan QR Code** and scan the image the bot posts.
Verify: `docker logs --tail 10 matrix-stack-mautrix-discord-1` → expect `Connected to Discord`.

Backfill is configured (`bridge.backfill.forward_limits.missed: -1` in the live config), so on
reconnect the bridge **refills every message missed during the outage** — no manual catch-up.

Fallback (token): private browser → Discord web → F12 → Network → copy `Authorization` header →
DM the bot `login-token user <token>`. Use a private window so closing it won't revoke the token.

**You no longer have to notice this yourself:** `scripts/discord-health.sh` (cron `*/10`) pings you
via the claude-notify-bot the moment the bridge logs out or stops — see *Monitoring* below.

Ref: https://docs.mau.fi/bridges/go/discord/authentication.html

### Messenger — `connect failure: 400` / `IRIS_DOMAIN subscribe PERMISSION DENIED`

Symptom: repeated `Unknown connect failure: <failure location="odn" reason="400"/>` and
`WarthogPermissionDeniedException` in logs; messages stop arriving. The bridge's CAT-refresh loop
cannot recover a revoked session.

```bash
# 1. Restart
ssh -i ~/.ssh/id_rsa root@YOUR_LXC_IP 'cd /opt/matrix-stack && docker compose restart mautrix-meta-fb'
# 2. DM @messengerbot:matrix.example.com → send: login-cookie
#    Follow the cURL prompt (copy the GraphQL request as cURL from a logged-in Facebook tab in
#    DevTools → Network → right-click any messenger.com/api/graphql request → Copy as cURL)
# 3. Close the browser tab WITHOUT logging out of Facebook (logout invalidates the session)
# 4. Verify: docker compose logs --tail 10 mautrix-meta-fb → expect message upserts, no 400 errors
```

Ref: https://etke.cc/help/bridges/mautrix-meta-messenger/

### WUD / updates

WUD is healthy (hourly cron). Calver bridges (meta, telegram, signal, etc.) auto-update.
Discord (`mautrix-discord`) is pinned at latest v0.7.6 (`wud.watch: false` / semver).
Image versions are **not** the cause of these disconnects.

### Monitoring — Discord disconnect alerts

`scripts/discord-health.sh` runs from root cron every 10 min on the LXC:

```cron
*/10 * * * * /opt/matrix-stack/scripts/discord-health.sh
```

It POSTs the claude-notify-bot webhook (→ encrypted Matrix DM) once per outage if the bridge
container is down or the logs show a `4004`/`4003`/auth failure in the last 15 min, and clears the
one-shot flag (`/run/discord-bridge-down`) when it next sees `Connected to Discord`. Reuses
`CLAUDE_NOTIFY_WEBHOOK_TOKEN` from `.env`; no extra service. Generalise to other bridges by adding
their container name + auth-failure pattern.

### Host: weekly reboot (reduce reconnect churn)

The LXC's `auto-update` (vendored `noloader/auto-update`) ran daily at 04:10 and rebooted on every
apt change — a daily cold reconnect that flagged Discord and tripped a startup DNS race. Switched to
**weekly** (Mondays) via a systemd drop-in *on the host* (not deploy.sh-managed):

```bash
mkdir -p /etc/systemd/system/auto-update.timer.d
printf '[Timer]\nOnCalendar=\nOnCalendar=Mon *-*-* 04:10:00\n' \
  > /etc/systemd/system/auto-update.timer.d/override.conf
systemctl daemon-reload && systemctl restart auto-update.timer
```

## Bring each bridge online (after deploy)

1. Log in to [Element](https://app.element.io) as `@admin:matrix.example.com`
2. DM `@whatsappbot:matrix.example.com` → send `login qr` → scan QR from WhatsApp mobile
3. DM `@telegrambot:matrix.example.com` → send `login` → enter phone + OTP
4. DM `@signalbot:matrix.example.com` → send `link` → scan from Signal mobile (Linked Devices)
5. DM `@discordbot:matrix.example.com` → send `login-qr` → scan from Discord mobile (Settings → Scan QR Code)
6. DM `@slackbot:matrix.example.com` → send `login` → follow OAuth flow
7. DM `@gmessagesbot:matrix.example.com` → send `login` → follow QR pairing flow
8. DM `@twitterbot:matrix.example.com` → send `login` → enter credentials
9. DM `@linkedinbot:matrix.example.com` → send `login` → follow cookie login flow
10. DM `@messengerbot:matrix.example.com` → send `login-cookie` with Facebook session cookies
11. DM `@instagrambot:matrix.example.com` → send `login-cookie` with Instagram session cookies

## GIFs tab in the sticker picker (Klipy)

The picker has a **Stickers | GIFs** switch. Sticker search stays local and never calls Klipy;
the GIFs tab has its own query, trending view (cached 30 min in localStorage), debounced search
and infinite scroll, all requested straight from the browser to `api.klipy.com` with the app key
from `stickers/web/klipy.json` (rendered by `render-configs.sh` from `KLIPY_APP_KEY`, gitignored;
the key is public by design). Testing-mode keys allow 100 requests/hour.

Sending a GIF: the widget asks Element for an OpenID token (`get_openid`, Element shows a one-time
"verify your identity" prompt) and POSTs it with the chosen Klipy GIF/WebP/MP4 URLs to
`/stickerpicker/api/gif`, the only manager path Caddy exposes publicly. The manager checks the
token via `/_matrix/federation/v1/openid/userinfo` (must be a local user), fetches only
`https://static.klipy.com/*.gif|.webp|.mp4` without redirects, uploads the real GIF (`md` size,
8MB cap) as `image/gif` as the sticker bot and returns the mxc. Items without a GIF fall back to the
WebP (2MB cap, MP4 converted when the WebP is static). The widget sends it as a regular `m.image`
message via widget `send_event` (capability
`org.matrix.msc2762.send.event:m.room.message#m.image`, Element asks once to approve it), so it
shows as a GIF, not a sticker. Unlike stickers, Element does not close the picker after sending. Note: uploading Klipy media to the homeserver
goes against Klipy's integration terms (no re-hosting without written approval), accepted knowingly.

## Discord bridge: locally patched build

`mautrix-discord` runs as `mautrix-discord-patched:<tag>`, built on LXC 114 from the upstream release
plus `bridges/discord/patches/*.patch` (WUD off for it):

- `0001-gif-as-new-message.patch`: when Discord resolves a link-only GIF message into an embed,
  upstream edits the Matrix text event into an `m.image`/`m.video`. Element can't render that edit
  ("Unable to show image due to error"). The patch sends the GIF as a new event (keeping the reply
  and the original timestamp), redacts the link event and repoints the bridge DB row at the new event.
  The bridge ignores its own ghosts' redactions, so nothing is deleted on Discord. Thread messages keep
  the upstream edit behaviour.
- `scripts/discord-patched-update.sh` (timer `discord-patched-update.timer`, daily ~06:40 UTC,
  installed by `install-discord-patched-update.sh`) checks GitHub for the latest release. On a new tag it
  downloads it, applies every patch, builds, `pg_dump`s `synapse_discord` to `/root/backups/`,
  switches the compose tag, waits for healthy (rolls back otherwise), and posts the result on
  infra-notify. If a patch no longer applies or the build fails, it stays on the current version,
  notifies once and retries only on a newer tag (`--force` to retry now). After a successful update,
  reconcile the new compose tag into this repo.

## Sygnal: locally patched build

`sygnal` runs as `sygnal-patched:<tag>` (WUD off for it), built on LXC 114 from
`matrixdotorg/sygnal:<tag>` plus `sygnal/patched/Dockerfile`. Upstream drops badge-only pushes whose
unread count is 0 ("Discarding notification since it contains no data"), so phones were never told a
chat was read on another device and kept stale notifications. The patch forwards a zero count like any
other value. `scripts/sygnal-patched-update.sh` (timer `sygnal-patched-update.timer`, daily ~06:50 UTC,
installed by `install-sygnal-patched-update.sh`) takes the newest `vX.Y.Z` tag from Docker Hub (GitHub
releases stopped at v0.15.1), refuses downgrades, rebuilds, switches the compose tag, waits for healthy
(rolls back otherwise) and reports on infra-notify. The build fails loudly if the patched lines change
upstream.

## X (Twitter) bridge: patched build from upstream main

`mautrix-twitter` runs as `mautrix-twitter-patched:<12-char main sha>` (WUD off for it), built on LXC 114
from the head of upstream `main` plus `bridges/twitter/patches/*.patch`. Main rather than a release
because sending Matrix stickers to X and many X Chat fixes landed after v0.2609.0 with no new release.
The patch fills the empty `body` of shared posts and cards, which the bridge sends with only
`com.beeper.linkpreviews` and which non-Beeper clients show as "Unknown message format".
`scripts/twitter-patched-update.sh` (timer `twitter-patched-update.timer`, daily ~07:20 UTC, installed by
`install-twitter-patched-update.sh`) rebuilds when main moves, dumps `synapse_twitter` to
`/root/backups/synapse_twitter-pre-<sha>.dump` (kept 14 days), switches the compose tag, waits for healthy
(rolls back otherwise) and reports on infra-notify. Main may migrate the database: going back to an older
build can need that dump restored.

## Telegram bridge note

`TELEGRAM_API_ID` and `TELEGRAM_API_HASH` in `.env` must be set before enabling the Telegram bridge. Get them from [my.telegram.org/apps](https://my.telegram.org/apps) — register a "personal use" app.

## Stickers

Hybrid setup: **MSC2545 native packs** (FluffyChat picker) + **maunium-style widget** at `/stickerpicker/` (Element Web/Desktop picker). Same images serve both.

### One-time setup

1. In `.env`: set `ENABLE_STICKERS=true`, fill `STICKERS_PASSWORD` (`openssl rand -hex 32`).
2. Run `./setup.sh` on the LXC — registers `@stickers:matrix.example.com` and builds the importer image.
3. In FluffyChat: create a new **unencrypted** room (e.g. `#stickers:matrix.example.com`), keep it invite-only.
4. Invite `@stickers:matrix.example.com` into that room and give them **power level ≥ 50** (room settings → roles).
5. Copy the room ID (e.g. `!abc123:matrix.example.com`) → paste into `STICKERS_ROOM_ID` in `.env`.
6. Run `./setup.sh` again to re-render configs.

### Sticker manager (web UI)

`matrix-sticker-manager` (profile `stickers`, port 8096, `stickers/manager/`, uv-managed deps) is the
main way to manage packs: create/rename/reorder/delete packs, set a pack icon, rename/reorder/move/delete
stickers, and drop any png/jpg/webp/heic/gif/mp4/webm/mov to turn it into a sticker (fit to 512px WebP,
animated for gif/video, ≤10 s with a start offset, re-encoded down to ≤2 MB). The 2 MB cap is our own
choice: Matrix only limits upload size; WhatsApp's sticker limits (500 KB animated, 100 KB static) are
not enforced here. Animated images go through Pillow (ffmpeg cannot decode animated WebP), video
through ffmpeg. New sticker ids/bodies = the filename stem in snake_case. Homelab: served at
`https://stickers.lan.bb-bbb.com` behind an Authentik proxy provider (`homelab-admins` only); the CT
firewall only lets Authentik (.28) reach 8096. Do not route it through Caddy, which is public.

- Every change writes both stores: the pack state event in the stickers room, as both the stable
  MSC2545 type `m.room.image_pack` (accepted May 2026) and the legacy `im.ponies.room_emotes` that
  FluffyChat still reads; the same `<pack_id>` state key, so clients that read both dedupe them and `web/packs/<id>.json` + `index.json` (Element widget). Pack id = state key and
  never changes; rename only changes the title. Deleting a pack blanks both state events (`{}`); media
  is never deleted, so already-sent stickers keep rendering.
- **Room state is the source of truth.** The manager long-polls `/sync` (filtered to the pack events of
  the stickers room, no timeline) and on every change re-reads the room state and rebuilds
  `web/packs/*.json`, `index.json` and the thumbs from it (`resync.py`, pure functions, unit-tested), so edits
  made in any client (HairyChat, FluffyChat, bot commands, `PUT` state) reach the manager UI (polls
  `/api/rev` every 5 s) and the Element widget within a second or so. A full refresh also runs every 5 min and
  after any sync error. Packs whose content is `{}` disappear; a pack is addressed by its state key (keys that
  are not `[A-Za-z0-9][A-Za-z0-9_.-]*`, or `index`/`thumbs`, are ignored). The resync never writes room state,
  so there are no echo loops. At startup the manager writes the ordering fields below where missing.
- **Ordering fields** (extensions shared with HairyChat): state event
  `io.github.basilelt.hairychat.pack_order` (state key `""`, `{"order": [packId, ...]}`; packs not listed come
  after the listed ones, in their previous order) and `pack["io.github.basilelt.hairychat.order"] = [shortcode, ...]`
  inside each pack event's `pack` object (Synapse sorts JSON keys, so image order would be lost otherwise;
  shortcodes not listed follow in their previous order). Without the fields, the previous manifest order is kept.
  Everything the manager writes maintains both (pack create/delete/reorder rewrites `pack_order`; sticker
  add/move/rename/reorder/delete rewrite the pack's list). Unit tests: `cd stickers/manager && uv run python -m unittest discover -s tests`.
- It also backfills `web/packs/thumbs/<media_id>.webp`. The widget loads those local thumbnails because Synapse's
  authenticated media makes `/_matrix/media/v3/download` 404 for unauthenticated clients.
- Uses `stickers_import_access_token` from `stickers/config.json`; the `@stickers` user needs PL ≥ 50.
- Every upload goes through `clean_webp`: a lossless RIFF rewrite that drops EXIF/XMP and turns a
  single-frame "animated" WebP into a static one (frame-sized canvas). WhatsApp stickers carry EXIF,
  and animated WebP + EXIF showed up as an empty box on Discord (Discord strips EXIF itself, which
  breaks such files). Packs imported by the `.wastickers` bot bypass this; re-upload them through the
  manager, or rerun the same cleanup.
- Caddy serves `/stickerpicker/` with `Cache-Control: no-cache` (thumbs: immutable, 1 year), otherwise
  the Element widget kept showing stale packs. `caddy/Caddyfile` is a single-file bind mount: editing it
  with `sed -i` (new inode) is invisible to the container until `docker restart matrix-stack-caddy-1`;
  `caddy reload` alone keeps the old file.

### Adding stickers from the stickers room (bot)

Post anything into the stickers room from any client: the bot (`stickers/bot.py`) downloads it and
hands it to the manager's `POST /api/import` (container-to-container, `matrix-sticker-manager:8096`),
so both paths share one conversion/cleanup:

- **Single file** (image, GIF, video, HEIC, or a sticker from another pack): converted and added to
  the **New** pack, created at the end of the tab list if missing. Sort it into a category in the manager.
- **Pack** (`.wastickers`, or any `.zip` of images/videos): becomes a new pack at the end, named from
  `metadata.json` or the file name. Never overwrites an existing pack (a name clash gets a suffix).

The bot reacts ✅ and replies with where it went, or ❌ with the reason. It skips everything that
predates its first start (`data/since_ts`). The same pack/single-file import works by dropping files in
the manager. The bot image is built `FROM` the previous image with only the scripts copied in, because
`requirements.txt` is unpinned (see the stickers rebuild gotcha). Never `compose build` it (the importer
service builds the unpinned `Dockerfile`); tag the current image first, then:

```bash
cd stickers && docker tag matrix-sticker-importer:local matrix-sticker-importer:rollback-$(date +%Y%m%d)
docker build -f Dockerfile.bot --build-arg BASE=matrix-sticker-importer:rollback-$(date +%Y%m%d) \
  -t matrix-sticker-importer:local .
cd .. && COMPOSE_PROFILES=$(cat .compose-profiles) docker compose up -d --no-deps matrix-sticker-bot
```

Pinned stack in that image: matrix-nio 0.25.2, python-olm 3.2.16, httpx 0.28.1.

#### Management commands

Messages starting with `!stickers` in the stickers room are executed when the sender is a local user with
power level ≥ 50 in that room (others get a refusal). The bot replies to the command message and calls the
manager API (`stickers/commands.py`, pure parsing + resolution, unit-tested with
`cd stickers && uv run --with httpx python -m unittest discover -s tests`). `<pack>` is a pack id or title,
case- and accent-insensitive (quote titles with spaces).

| Command | Effect |
|---|---|
| `!stickers help` | list the commands |
| `!stickers list` / `list <pack>` | packs with counts, in order / shortcodes of a pack |
| `!stickers rename <pack> <shortcode> <new>` | rename the shortcode (body too) |
| `!stickers move <pack> <shortcode> <target_pack>` | move (shortcode gets a suffix on clash) |
| `!stickers delete <pack> <shortcode>` | delete a sticker (media kept) |
| `!stickers order <pack> <sc1> <sc2> ...` | listed shortcodes first, the rest keep their order |
| `!stickers pack new <title>` / `pack rename <pack> <title>` / `pack delete <pack>` | pack lifecycle |
| `!stickers pack order <p1> <p2> ...` | listed packs first |
| `!stickers pack icon <pack> <shortcode>` | pack icon |

Reply forms (handy on mobile): reply to a sticker with `!stickers rename <new>`, `move <pack>`, `delete` or
`icon`; the sticker is found by its mxc URL across packs. This works for stickers sent from a pack and for
images the bot imported (it remembers event id → imported mxc in `data/imported.json`); other posted images
are re-encoded on import and cannot be matched, use the full form.

#### Legacy CLI importer

`import.py` (profile `stickers`, `matrix-sticker-importer`) still works but bypasses conversion and
overwrites a pack with the same id. Prefer the manager or the bot:

```bash
# copy pack to LXC
scp my-cats.wastickers root@YOUR_LXC_IP:/opt/matrix-stack/stickers/input/

# import (uploads images, writes MSC2545 state event + widget manifest)
ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && \
  docker compose run --rm --no-deps matrix-sticker-importer /input/my-cats.wastickers"

# import a folder of WebP/PNG instead of a ZIP
ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && \
  docker compose run --rm --no-deps matrix-sticker-importer /input/my-folder/"
```

Re-running the same pack updates the state event + manifest in place (idempotent).

### Using stickers in FluffyChat (native MSC2545)

1. Open FluffyChat → Settings → Stickers & Emojis → "Add a sticker room".
2. Enter the stickers room alias (e.g. `#stickers:matrix.example.com`) → subscribe.
3. Packs imported by the importer appear in the sticker picker across all rooms.

### Using stickers in Element Web/Desktop (widget)

The widget is served at `https://matrix.example.com/stickerpicker/`.

To enable the **sticker button** in the Element composer, run this once per account (replace `<userid>` and `<token>`):

```bash
curl -s -X PUT \
  "https://matrix.example.com/_matrix/client/v3/user/<userid>/account_data/m.widgets" \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "stickerpicker": {
      "content": {
        "type": "m.stickerpicker",
        "url": "https://matrix.example.com/stickerpicker/",
        "name": "Stickerpicker",
        "data": {}
      },
      "state_key": "stickerpicker",
      "type": "m.widget",
      "id": "stickerpicker",
      "sender": "<userid>"
    }
  }'
```

Get your access token from Element → Settings → Help & About → Access Token.

### Bots space

The space in `FAVORITES_SPACE_ID` (variable name kept for compatibility) is shown as **Bots** and holds
the stickers room plus the bot DMs.
The space is owned by `@admin` (PL 100, basile has PL 0): edit it with a temporary
`mas-cli manage issue-compatibility-token admin <device>` token, then `POST /logout` with it.
To pin the stickers room (or any other room) inside it:

1. Create a private space in FluffyChat (+ → New Space, invite-only, encryption off).
2. Copy the space's room ID (FluffyChat: room info → Internal room ID).
3. Set `FAVORITES_SPACE_ID=!<room-id>:matrix.example.com` in `.env` on the LXC.
4. Re-run `./setup.sh` — it wires `m.space.child` (space → stickers room) and `m.space.parent` (stickers room → space) idempotently.

To add more rooms to the space later, run this once per room (replace placeholders):
```bash
curl -s -X PUT \
  "https://matrix.example.com/_matrix/client/v3/rooms/<SPACE_ID>/state/m.space.child/<ROOM_ID>" \
  -H "Authorization: Bearer <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{"via":["matrix.example.com"],"suggested":false}'
```

### Where to get .wastickers files

- Export from the **Sticker Maker** or **sticker.ly** Android/iOS app (any pack you have installed).
- Download with a third-party tool like [wa-sticker-exporter](https://github.com/nicolo-ribaudo/wa-sticker-exporter).
- Hand-build a folder of WebP images (max 512×512, ≤30 per pack).

## Claude notify bot

Receives a webhook POST and forwards it as an encrypted Matrix message. Intended for alerting from Claude Code or CI.

1. In `.env`: set `ENABLE_CLAUDE_NOTIFY=true`, fill `CLAUDE_NOTIFY_WEBHOOK_TOKEN` (`openssl rand -hex 32`), set `CLAUDE_NOTIFY_ROOM_ID` to the target room ID.
2. Run `./setup.sh` on the LXC.
3. Wire the Cloudflare tunnel to forward `https://notify.example.com` → `http://YOUR_LXC_IP:8095` — the bot only listens on `127.0.0.1:8095` and **must** sit behind the tunnel; it is not safe to expose directly.

Send a notification:
```bash
curl -s -X POST https://notify.example.com/notify \
  -H "Authorization: Bearer <CLAUDE_NOTIFY_WEBHOOK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"message": "Deploy finished"}'
```

### Seerr requests

With `SEERR_URL`, `SEERR_PUBLIC_URL`, `SEERR_API_KEY` and `SEERR_WEBHOOK_TOKEN` set, the bot creates the encrypted
room "Seerr requests" and accepts Seerr's default webhook payload on `POST /seerr`. Each new request is
posted with its poster; `MATRIX_USER` reacts ✅ to accept or ❌ to refuse. Reactions left while the bot was down are
applied at startup. Tests, from `claude-notify-bot/`:
`uv run --no-project --with matrix-nio --with aiohttp --with cryptography --with pytest pytest tests`.

## hairy-server (HairyChat transcription and translation device)

`hairy-server/` is a headless Matrix device (Go, mautrix-go, E2EE, SQLite stores) that logs in as
`MATRIX_USER` itself. It transcribes every new voice message (`m.audio`, any joined room) with a
remote Whisper server (Wyoming protocol, `large-v3-turbo`) and translates messages on request
(`POST /translate`, LibreTranslate-style API), talking to HairyChat clients through the encrypted
sync room defined in HairyChat's `docs/transcript-sync.md`. Compose service `hairy-server`,
profile `hairy-server`.

Setup:

1. Issue a compatibility token for a fixed device id (MAS has password login disabled):
   `mas-cli manage issue-compatibility-token <MATRIX_USER> HAIRYSERVER`.
2. `.env`: `ENABLE_HAIRY_SERVER=true`, `HAIRY_SERVER_ACCESS_TOKEN`, `HAIRY_SERVER_DEVICE_ID`
   (same id as in step 1), optionally `HAIRY_SERVER_WYOMING_ADDR` (default `192.168.1.27:10300`)
   and `HAIRY_SERVER_TRANSLATE_URL` (default `http://192.168.1.27:10400`).
3. Put the account's **recovery key** (the Element/HairyChat "security key", one line) in
   `hairy-server/recovery.key`. It is used on every start to cross-sign this device from SSSS, so
   other clients share Megolm keys with it, and to load the key backup (old messages). Without it
   the service still runs but logs a warning and stays unverified: other devices will not send it
   room keys and it only sees messages sent after it joined.
4. `./render-configs.sh && docker compose up -d --build hairy-server`.
5. Once the log shows `device cross-signed with the recovery key` and `key backup loaded`, empty the key file
   (`shred -n1 -z hairy-server/recovery.key && : > hairy-server/recovery.key`) and keep the key only in Infisical
   (`MATRIX_RECOVERY_KEY`). The signature stays on the homeserver, so the device stays verified; the startup warning
   `recovery key file is empty` is expected. Put the key back only to re-verify (new device id).

The container is read-only, drops all capabilities, has `no-new-privileges`, 1 GB / 2 CPU / 128 pids limits, and
each ffmpeg decode is killed after 2 minutes, because it decodes audio sent by anyone who messages the account.

The Proxmox firewall must let this LXC reach the voice-ai LXC on 10300 and 10400 (both directions are in
`infra/proxmox/firewall/gen.py` of the parent repo). Its first sync of a busy account takes a minute or two.

`config.json` has the same fields as the environment overrides `HAIRY_HOMESERVER`, `HAIRY_USER_ID`,
`HAIRY_ACCESS_TOKEN`, `HAIRY_DEVICE_ID`, `HAIRY_RECOVERY_KEY_FILE`, `HAIRY_WYOMING_ADDR`,
`HAIRY_TRANSLATE_URL`, `HAIRY_DATA_DIR`, `HAIRY_MODEL`, `HAIRY_LOG_LEVEL`. The crypto store and sync
token live in the `hairy-server-data` volume (`/app/data`). **Do not wipe the volume while keeping the
device id**: the device's keys are already on the server and it will refuse to start (`olm account is not
marked as shared`). Issue a new token with a new device id (and delete the old device) instead.

Like `claude-notify-bot`, `hairy-server/config.json` is re-rendered on every `render-configs.sh`
run; push the `.tmpl` together with any live edit. It talks to Caddy (`http://caddy:8080`), not to Synapse.

Tests: `hairy-server/e2e/run.sh` builds the test image, starts a throwaway Synapse from the HairyChat
repo (`HAIRYCHAT_DIR`, default `~/Documents/Github/perso/hairychat`), runs unit and end-to-end tests
against stub Wyoming and translation servers, and removes its containers.

## Push gateway (Sygnal)

`sygnal` (profile `sygnal`, `matrixdotorg/sygnal`, host port 8097 → 5000) delivers HairyChat push
notifications through FCM HTTP v1. Apps `io.github.basilelt.hairychat` and
`io.github.basilelt.hairychat.*` (the app appends the device ID, truncated to 64 chars) map to one
`gcm`/`v1` pushkin. Sygnal rejects notify requests for any other app ID.

1. In `.env`: `ENABLE_SYGNAL=true`, `HAIRYCHAT_FCM_PROJECT_ID`, and either
   `HAIRYCHAT_FCM_SERVICE_ACCOUNT_JSON` or drop the file at `sygnal/service-account.json` (0600).
   Both are Infisical secrets (project `proxmox-stack`, env `prod`); never commit the JSON.
2. Render only the sygnal bits, not the whole script (it overwrites bot configs): copy
   `sygnal/sygnal.yaml.tmpl` to the LXC, `envsubst` it into `sygnal/sygnal.yaml`, then
   `COMPOSE_PROFILES=$(cat .compose-profiles) docker compose up -d sygnal` (add `sygnal` to `.compose-profiles`).
3. Route: cloudflared ingress `push.<DOMAIN>` → `http://<LXC_IP>:8097`, DNS CNAME to the tunnel, firewall
   IN `.7` → 8097 on CT 114 and OUT `.14:8097` on CT 104.
4. Technitium needs `push.<DOMAIN>` A → the Cloudflare anycast IPs (same as `ncbackup`), NOT `.13`:
   Synapse's `ip_range_blacklist` refuses private addresses for push, so it must resolve the public edge.

Pusher URL to enter in HairyChat (Settings → Notifications → push gateway):
`https://push.<DOMAIN>/_matrix/push/v1/notify`

Check: `curl -s -X POST https://push.<DOMAIN>/_matrix/push/v1/notify -H 'Content-Type: application/json' -d '{"notification":{"devices":[{"app_id":"io.github.basilelt.hairychat.test","pushkey":"fake"}],"event_id":"$e","room_id":"!r:x","type":"m.room.message","prio":"high"}}'`
returns `{"rejected":["fake"]}`.

## Verification checklist

- [ ] `curl -s https://matrix.example.com/_matrix/client/versions | python3 -m json.tool` → JSON with `versions`
- [ ] Element login as `@admin:matrix.example.com` works
- [ ] Each bridge bot responds to `help` in DM
- [ ] `ssh root@YOUR_LXC_IP "systemctl list-timers | grep auto-update"`
- [ ] `ssh root@YOUR_LXC_IP "cd /opt/matrix-stack && docker compose logs wud"`

## Multi-user bridges & double puppeting

Every bridgev2 ("megabridge") config grants `"matrix.bb-bbb.com": user` in its `permissions:`
block — any local Matrix user can log their own account into any bridge (their own
WhatsApp/Telegram/Signal/etc.), get their own portals, and double-puppet as themselves. The
`"*"` wildcard default is `block` (fixed 2026-07-10 — `setup.sh`'s bridge-config generator used
to translate the bridge's own default `relaybot` value to `"*": relay`, which is the opposite of
per-user separation: it would let unauthenticated/unmatched senders talk through the bridge bot
as a shared relay identity instead of requiring their own login). `relay.enabled` stays `false`
everywhere.

**Double puppeting** uses a single shared `doublepuppet` appservice `as_token`
(`synapse/appservices/doublepuppet-registration.yaml`), referenced by each bridge as
`double_puppet.secrets: { matrix.bb-bbb.com: as_token:<TOKEN> }` (the "modern"/bridgev2 method —
works for whatsapp, telegram, signal, slack, gmessages, twitter, meta-fb, meta-ig, linkedin).

**discord and googlechat are legacy-format bridges and CANNOT use that method.** They only
support `login_shared_secret_map: { matrix.bb-bbb.com: <secret> }`, which authenticates via the
**`matrix-synapse-shared-secret-auth` Synapse password_provider module** — a completely
different mechanism, and that module **is not installed** in this stack (confirmed: no
`password_providers:` block in `homeserver.yaml`, module not importable in the synapse
container). Wiring the doublepuppet as_token into `login_shared_secret_map` (as `setup.sh` used
to do, and as this session initially tried) does NOT work — it just produces repeated
`Failed to login with shared secret: M_FORBIDDEN` on every bridge restart. `setup.sh` leaves
`login_shared_secret_map` empty for these two bridges now; double-puppeting for discord/
googlechat requires either installing that module (own Synapse password-provider, needs a
custom-built Synapse image or a sidecar) or per-user manual `login-matrix` (paste an access
token). Bridging itself is unaffected — only the "sent as you" cosmetic ghost styling.

## Gotchas / Lessons

### Signal bridge: sending images fails — "failed to reupload media" (upload attributes 400)

**Symptom (2026-11-05):** Images sent from Matrix to Signal bounce with "Your message was not bridged: failed to reupload media"; bridge logs `failed to decode upload attributes: unexpected response status 400`.

**Cause:** Signal's server started requiring `uploadLength` when requesting an attachment upload form. Fixed upstream in mautrix/signal#703 (2026-11-04), not yet in a calver release.

**Fix:** bridge pinned to main-branch build `a630835d...-amd64`. WUD cannot compare a commit-sha tag, so it will not auto-update this one. `signal-release-watch.timer` (installed by `install-signal-release-watch.sh`) checks every 6h for `v0.2611.0`/`v0.2612.0`, swaps the live compose tag, recreates the bridge and disables itself. After it fires, reconcile the live tag into this repo.

### Signal bridge: group messages fail — "missing sender key state" (error 80)

**Symptom:** Sending a message from Matrix into a Signal group fails. The bridge bot
posts:
> ⚠️ Your message may not have been bridged: failed to encrypt group message:
> 80: missing sender key state for distribution ID `<uuid>`

Logs also show `"Reusing existing sender key"` immediately before the error — so the
bridge never regenerates the key.

**Cause:** The bridge (mautrix-signal / signalmeow) re-linked to Signal, which assigned
a new `device_id`. The sender-key tracking table
(`signalmeow_outbound_sender_key_info`) is keyed by `(account_id, group_id)` only —
no device column — so it still points at a `distribution_id` whose
`SenderKeyRecord` was stored under the **old** device id. At encrypt time signalmeow
looks up the own sender key under the **current** device, finds nothing, and fails.
Because the tracking row says "already shared", the bridge loops forever without
regenerating.

**Fix** (run on the LXC, DB = `synapse_signal`):

```bash
# 1. Stop the bridge (prevent in-memory cache from re-writing the row)
docker compose stop mautrix-signal

# 2. Delete the stale outbound sender-key info for the affected group
#    (do NOT touch signalmeow_sender_keys — inbound keys from members live there)
docker compose exec -T postgres psql -U postgres -d synapse_signal -c "
  DELETE FROM signalmeow_outbound_sender_key_info
  WHERE account_id = '<your-aci-uuid>'
    AND group_id = '<group-id-from-logs>';
"

# 3. Restart the bridge — it will generate a fresh distribution_id on the next send
docker compose start mautrix-signal
```

**Verify:** Send a real message into the group from Matrix, then check:
```bash
docker compose logs --tail=60 mautrix-signal | grep -iE "sender key|distribut|encrypt|error"
```
A **new** `distribution_id` (≠ the old one) should appear, SenderKeyDistributionMessages
go out to members, and the message delivers without error.

**Escalation** (only if regeneration still doesn't happen): also delete the orphaned
own `SenderKeyRecord`:
```sql
DELETE FROM signalmeow_sender_keys
WHERE account_id = '<aci-uuid>'
  AND sender_uuid = '<aci-uuid>'
  AND distribution_id = '<old-distribution-id>';
```
Then restart and retest.

### Instagram bridge: TRANSIENT_DISCONNECT / "failed to send sync tasks: timeout waiting for response"

**Symptom:** The Instagram bridge shows **TRANSIENT_DISCONNECT** in mautrix-manager and loops
in the logs:
```
Failed to handle connect ack: "failed to send sync tasks: timeout waiting for response"
Error reading message from socket: "use of closed network connection"
Error in connection, reconnecting   (backoff 2s → 4s → … → 300s)
```
Re-logging with fresh cookies does not help. The Facebook bridge (same image) continues to work.

**Cause:** Meta changed the Instagram app ID in the MQTT layer. The old bridge image has the
stale hardcoded ID — MQTT connects but sync tasks receive no ack → timeout → socket closed →
TRANSIENT_DISCONNECT loop. Because FB uses a different app ID, it is unaffected.

**Fix:** Bump the `mautrix/meta` image to the patch release that contains the corrected app ID
(v26.05.1 = `v0.2605.1`). Then pull and recreate the two meta services:

```bash
cd /opt/matrix-stack
# 1. Edit docker-compose.yml: change both meta lines to the new tag, e.g. v0.2605.1
# 2. Pull + recreate (session cookies persist in the bridge volume — no re-login needed)
docker compose pull mautrix-meta-fb mautrix-meta-ig
docker compose up -d mautrix-meta-fb mautrix-meta-ig
```

**Verify:** Watch logs for ≥5 min — the `failed to send sync tasks` → `reconnecting` loop must
be **absent**, and a successful connected/sync line must appear:
```bash
docker compose logs -f --since 1m mautrix-meta-ig 2>&1 | grep -iE "connect|sync|error"
```
Send a test IG DM from Matrix and confirm delivery both ways.

**Note:** WUD may not flag this update if the registry config is wrong. The correct config
requires `WUD_REGISTRY_GITLAB_MAUDEV_URL=https://dock.mau.dev` (registry host) **and**
`WUD_REGISTRY_GITLAB_MAUDEV_AUTHURL=https://mau.dev` (JWT auth host). Without `_AUTHURL`,
WUD logs `Unsupported Registry unknown` for all mautrix images every cron and never checks tags.
The tag regex `^v0\.\d{4}\.\d+$` already matches patch releases like `v0.2605.1`.
