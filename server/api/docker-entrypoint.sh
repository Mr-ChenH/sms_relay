#!/bin/sh
set -eu

if [ "$(id -u)" -eq 0 ]; then
    mkdir -p /data
    if ! setpriv --reuid=10001 --regid=10001 --clear-groups test -w /data \
        || { [ -e /data/smshub.db ] && ! setpriv --reuid=10001 --regid=10001 --clear-groups test -w /data/smshub.db; }; then
        chown -R 10001:10001 /data
    fi

    # Collect numeric GIDs from dialout/uucp, optional SMS_HUB_SERIAL_GID, and any mapped /dev/ttyACM* /dev/ttyUSB*
    # so UID 10001 keeps serial access even after USB bridges are unplugged and hot-replugged on the host.
    gids="20"
    if [ -n "${SMS_HUB_SERIAL_GID:-}" ]; then
        gids="${gids},${SMS_HUB_SERIAL_GID}"
    fi
    for dev in /dev/ttyACM* /dev/ttyUSB*; do
        if [ -c "$dev" ]; then
            dev_gid="$(stat -c '%g' "$dev" 2>/dev/null || true)"
            if [ -n "$dev_gid" ] && [ "$dev_gid" != "0" ]; then
                case ",${gids}," in
                    *",${dev_gid},"*) ;;
                    *) gids="${gids},${dev_gid}" ;;
                esac
            fi
            chown 10001:10001 "$dev" 2>/dev/null || chmod 0666 "$dev" 2>/dev/null || true
        fi
    done

    exec setpriv --reuid=10001 --regid=10001 --groups="$gids" "$@"
fi

exec "$@"
