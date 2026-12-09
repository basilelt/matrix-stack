#!/usr/bin/env bash
set -euo pipefail

cat >/etc/systemd/system/discord-patched-update.service <<'UNIT'
[Unit]
Description=Rebuild mautrix-discord from the latest release with local patches
After=docker.service

[Service]
Type=oneshot
ExecStart=/opt/matrix-stack/scripts/discord-patched-update.sh
UNIT

cat >/etc/systemd/system/discord-patched-update.timer <<'UNIT'
[Unit]
Description=Check daily for a new mautrix-discord release

[Timer]
OnCalendar=*-*-* 06:40:00
RandomizedDelaySec=20m
Persistent=true

[Install]
WantedBy=timers.target
UNIT

systemctl daemon-reload
systemctl enable --now discord-patched-update.timer
