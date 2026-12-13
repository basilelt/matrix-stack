#!/usr/bin/env bash
set -euo pipefail

cat >/etc/systemd/system/twitter-patched-update.service <<'UNIT'
[Unit]
Description=Rebuild mautrix-twitter from the head of upstream main with local patches
After=docker.service

[Service]
Type=oneshot
ExecStart=/opt/matrix-stack/scripts/twitter-patched-update.sh
UNIT

cat >/etc/systemd/system/twitter-patched-update.timer <<'UNIT'
[Unit]
Description=Check daily for new mautrix-twitter commits

[Timer]
OnCalendar=*-*-* 07:20:00
RandomizedDelaySec=20m
Persistent=true

[Install]
WantedBy=timers.target
UNIT

systemctl daemon-reload
systemctl enable --now twitter-patched-update.timer
