#!/bin/sh
set -eu

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    if systemctl is-active --quiet shairport-sync 2>/dev/null; then
        echo "sdm-ctl: NOTE — external shairport-sync.service is active and may occupy TCP port 5000."
        echo "sdm-ctl: To use built-in AirPlay (RAOP), stop it: systemctl disable --now shairport-sync"
    fi
    systemctl daemon-reload
    systemctl enable sdm-ctl >/dev/null 2>&1 || true
    systemctl restart sdm-ctl >/dev/null 2>&1 || true
fi
