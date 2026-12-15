#!/bin/sh
# sdm-ro-appliance — Turnkey Read-Only RootFS / Zero-Flash-Wear Appliance helper for DietPi & Debian SBCs.
set -eu

cmd="${1:-status}"
persist="${2:-}"

root_opts() {
    awk '$2 == "/" && $3 != "rootfs" { print $4 }' /proc/mounts | tail -n 1
}

is_root_ro() {
    opts="$(root_opts)"
    case ",$opts," in
        *,ro,*) return 0 ;;
        *) return 1 ;;
    esac
}

case "$cmd" in
    status)
        opts="$(root_opts)"
        mode="READ-WRITE (rw)"
        if is_root_ro; then
            mode="READ-ONLY APPLIANCE (ro)"
        fi
        echo "RootFS (/):      $mode [$opts]"
        echo "tmpfs (/tmp):    $(awk '$2 == "/tmp" { print $3 " [" $4 "]" }' /proc/mounts || echo 'none')"
        echo "tmpfs (/var/log):$(awk '$2 == "/var/log" { print " " $3 " [" $4 "]" }' /proc/mounts || echo ' none')"
        echo "Swap active:     $(awk 'NR>1 { print $1 }' /proc/swaps | tr '\n' ' ' || echo 'none')"
        ;;

    enable-ro)
        echo "[sdm-ro-appliance] Preparing Zero-Write Read-Only RootFS..."
        swapoff -a 2>/dev/null || true
        if ! awk '$2 == "/var/tmp" { found=1 } END { exit !found }' /proc/mounts; then
            mount -t tmpfs -o size=32M,noatime,lazytime,nodev,nosuid,mode=1777 tmpfs /var/tmp 2>/dev/null || true
        fi
        if [ "$persist" = "--persist" ] && [ -f /etc/fstab ]; then
            if [ ! -f /etc/fstab.sdm-bak ]; then
                cp -a /etc/fstab /etc/fstab.sdm-bak
            fi
            sed -i -E '/[[:space:]]\/[[:space:]]+ext4/ s/\brw\b/ro/' /etc/fstab
            sed -i -E 's/^([^#].*[[:space:]]swap[[:space:]])/#sdm-ro# \1/' /etc/fstab
            if ! grep -q '[[:space:]]/var/tmp[[:space:]]' /etc/fstab; then
                echo "tmpfs /var/tmp tmpfs size=32M,noatime,lazytime,nodev,nosuid,mode=1777 0 0" >> /etc/fstab
            fi
            echo "[sdm-ro-appliance] Updated /etc/fstab (backup at /etc/fstab.sdm-bak)."
        fi
        sync
        mount -o remount,ro /
        echo "[sdm-ro-appliance] RootFS is now READ-ONLY (power-cut safe). sdm-ctl commits settings atomically via MS_REMOUNT."
        ;;

    disable-ro)
        mount -o remount,rw /
        if [ "$persist" = "--persist" ] && [ -f /etc/fstab.sdm-bak ]; then
            cp -a /etc/fstab.sdm-bak /etc/fstab
            echo "[sdm-ro-appliance] Restored /etc/fstab from /etc/fstab.sdm-bak."
        fi
        echo "[sdm-ro-appliance] RootFS is now READ-WRITE (ready for apt / maintenance)."
        ;;

    *)
        echo "Usage: sdm-ro-appliance {status|enable-ro [--persist]|disable-ro [--persist]}" >&2
        exit 2
        ;;
esac
