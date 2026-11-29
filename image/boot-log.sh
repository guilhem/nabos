# shellcheck shell=sh
# Shared by the signed install-check and the standalone recovery initrd.
# Call only after verifying the target disk geometry. $3 is private scratch in /run.
boot_log_update() (
    mode=$1 disk=$2 scratch=$3
    start=$((NABOS_BOOT_LOG_OFFSET / NABOS_SECTOR_SIZE))
    count=$((NABOS_BOOT_LOG_SIZE / NABOS_SECTOR_SIZE))
    # A short read can succeed at EOF. Require every byte of the range.
    read_hash() {
        dd if="$disk" of="$scratch" bs="$NABOS_SECTOR_SIZE" skip="$1" count="$2" iflag=fullblock status=none &&
            [ "$(stat -c %s "$scratch")" = "$(( $2 * NABOS_SECTOR_SIZE ))" ] &&
            digest=$(sha256sum "$scratch") && digest=${digest%% *}
    }

    read_hash "$start" 1 || return 1
    case $mode in
        initialize)
            [ "$digest" != "$NABOS_BOOT_LOG_HEADER_SHA256" ] || return 0
            read_hash "$start" "$count" || return 1
            if [ "$digest" != "$NABOS_BOOT_LOG_EMPTY_SHA256" ]; then
                echo "nabos: preserving unrecognized data in boot history area" >&2
                return 0
            fi
            printf '%s' "$NABOS_BOOT_LOG_MAGIC" > "$scratch" &&
                truncate -s "$NABOS_SECTOR_SIZE" "$scratch" &&
                dd if="$scratch" of="$disk" bs="$NABOS_SECTOR_SIZE" seek="$start" count=1 conv=fsync,notrunc status=none &&
                read_hash "$start" 1 && [ "$digest" = "$NABOS_BOOT_LOG_HEADER_SHA256" ]
            ;;
        reset)
            if [ "$digest" != "$NABOS_BOOT_LOG_HEADER_SHA256" ]; then
                echo "nabos: boot history area is unprovisioned or unrecognized, preserving it" >&2
                return 0
            fi
            # Leave the ownership marker intact so an interrupted wipe can resume.
            start=$((start + 1))
            count=$((count - 1))
            dd if=/dev/zero of="$disk" bs="$NABOS_SECTOR_SIZE" seek="$start" count="$count" conv=fsync,notrunc status=none &&
                read_hash "$start" "$count" && [ "$digest" = "$NABOS_BOOT_LOG_EMPTY_RECORDS_SHA256" ]
            ;;
        *) return 1 ;;
    esac
)
