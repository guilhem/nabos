#!/usr/bin/env bash
# Stream two snapshots over SSH; never write a sample to the card being measured.
set -euo pipefail
export LC_ALL=C
root=${NABOS_METRICS_ROOT:-}
seconds=${1:-120}
if [[ ! $seconds =~ ^[1-9][0-9]*$ ]]; then
    echo 'Expected a positive whole number of seconds' >&2
    exit 2
fi

snapshot() {
    local unit
    awk '{print "uptime", $1}' "$root/proc/uptime"
    awk '{print "sectors", $7}' "$root/sys/block/mmcblk0/stat"
    for unit in nabos.service nab-hardware.service device-core.service; do
        systemctl show -p InvocationID -p CPUUsageNSec -p MemoryCurrent "$unit" |
            awk -F= -v unit="$unit" '
                $1 == "InvocationID" { id = $2 }
                $1 == "CPUUsageNSec" { cpu = $2 }
                $1 == "MemoryCurrent" { mem = $2 }
                END {
                    if (!length(id) || cpu !~ /^[0-9]+$/ || mem !~ /^[0-9]+$/) {
                        print unit, "missing service or accounting data" > "/dev/stderr"
                        exit 1
                    }
                    print unit, id, cpu, mem
                }'
    done
}

{
    snapshot
    sleep "$seconds"
    snapshot
} | awk '
    $1 == "uptime" && $2 ~ /^[0-9]+([.][0-9]+)?$/ { samples++; elapsed = $2 - start; start = $2; next }
    $1 == "sectors" && $2 ~ /^[0-9]+$/ { card++; written = ($2 - sectors) * 512; sectors = $2; next }
    !($1 in id) { id[$1] = $2; cpu[$1] = $3; next }
    {
        if (id[$1] != $2 || $3 < cpu[$1]) {
            print $1, "restarted; discard sample" > "/dev/stderr"
            exit 1
        }
        delta[$1] = $3 - cpu[$1]; memory[$1] = $4
    }
    END {
        if (samples != 2 || card != 2 || length(delta) != 3 || elapsed <= 0 || written < 0) exit 1
        printf "elapsed_s=%.2f written_bytes=%.0f\n", elapsed, written
        for (u in delta)
            printf "%s cpu_pct=%.2f memory_bytes=%s\n", u, delta[u] / (elapsed * 1e7), memory[u]
    }'
