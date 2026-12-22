#!/bin/sh
set -eu

tz_raw="${SMS_HUB_TIMEZONE:-${TZ:-}}"
tz_name="${tz_raw#:}"
case "$tz_name" in
    localtime|local|/etc/localtime)
        unset TZ
        if [ "$(id -u)" -eq 0 ]; then
            rm -f /etc/timezone 2>/dev/null || true
        fi
        ;;
    ''|/*|*..*) ;;
    *)
        if [ -f "/usr/share/zoneinfo/$tz_name" ]; then
            export TZ="$tz_name"
            if [ "$(id -u)" -eq 0 ]; then
                ln -snf "/usr/share/zoneinfo/$tz_name" /etc/localtime 2>/dev/null || true
                printf '%s\n' "$tz_name" > /etc/timezone 2>/dev/null || true
            fi
        fi
        ;;
esac

if [ "$(id -u)" -eq 0 ]; then
    db_path="${SMS_HUB_DB_PATH:-/data/smshub.db}"
    db_dir="$(dirname "$db_path")"
    mkdir -p /data "$db_dir"
    need_chown=0
    if ! setpriv --reuid=10001 --regid=10001 --clear-groups test -w "$db_dir"; then
        need_chown=1
    fi
    for f in "$db_path" "${db_path}-wal" "${db_path}-shm"; do
        if [ -e "$f" ] && ! setpriv --reuid=10001 --regid=10001 --clear-groups test -w "$f"; then
            need_chown=1
        fi
    done
    if [ "$need_chown" -eq 1 ]; then
        chown -R 10001:10001 "$db_dir"
    fi

    # Collect numeric GIDs from dialout/uucp, optional SMS_HUB_SERIAL_GID, and any mapped /dev/ttyACM* /dev/ttyUSB*
    # so UID 10001 keeps serial access even after USB bridges are unplugged and hot-replugged on the host.
    gids="20"
    add_gid() {
        gid_val="$1"
        case "$gid_val" in
            ''|*[!0-9]*|0) return 0 ;;
        esac
        case ",${gids}," in
            *",${gid_val},"*) ;;
            *) gids="${gids},${gid_val}" ;;
        esac
    }
    if [ -n "${SMS_HUB_SERIAL_GID:-}" ]; then
        case "$SMS_HUB_SERIAL_GID" in
            *[!0-9]*) echo "warning: ignoring non-numeric SMS_HUB_SERIAL_GID=$SMS_HUB_SERIAL_GID" >&2 ;;
            *) add_gid "$SMS_HUB_SERIAL_GID" ;;
        esac
    fi
    for dev in /dev/ttyACM* /dev/ttyUSB*; do
        if [ -c "$dev" ]; then
            dev_gid="$(stat -c '%g' "$dev" 2>/dev/null || true)"
            add_gid "$dev_gid"
            chown 10001:10001 "$dev" 2>/dev/null || chmod 0666 "$dev" 2>/dev/null || true
        fi
    done

    exec setpriv --reuid=10001 --regid=10001 --groups="$gids" "$@"
fi

exec "$@"
