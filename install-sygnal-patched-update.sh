#!/usr/bin/env bash
set -euo pipefail

cat >/etc/systemd/system/sygnal-patched-update.service <<'UNIT'
[Unit]
Description=Rebuild Sygnal from the latest release with the local zero-count patch
After=docker.service

[Service]
Type=oneshot
ExecStart=/opt/matrix-stack/scripts/sygnal-patched-update.sh
UNIT

cat >/etc/systemd/system/sygnal-patched-update.timer <<'UNIT'
[Unit]
Description=Check daily for a new Sygnal release

[Timer]
OnCalendar=*-*-* 06:50:00
RandomizedDelaySec=20m
Persistent=true

[Install]
WantedBy=timers.target
UNIT

systemctl daemon-reload
systemctl enable --now sygnal-patched-update.timer
