# Raspberry Pi Zero W runtime measurements

Use a physical **Zero W (ARMv6)** and the normal read-only NabOS image. Host
fixtures test the arithmetic only. Do not mix measurements with Zero 2 results.

## Conditions

Record the image version and commit, board revision, card model, power supply,
clock source, Wi-Fi conditions, enabled integrations and sound pack status.
Check `uname -m`, `cat /etc/nabos/release`, `findmnt -no OPTIONS /`,
`findmnt -no OPTIONS /etc`, `findmnt -no SOURCE /data` and `systemctl --failed`.
Reject volatile data, writable roots, boot recovery, throttling or service restarts.
Use an already authorized SSH connection on a trusted LAN. Do not install tools
on the device, change systemd restrictions or copy raw bus traffic into reports.

After boot, wait for the health verdict and for downloads to finish. Keep the
rabbit awake and idle. Disable automatic announcements for the duration, then
restore the original settings. Repeat each sample three times, changing only
one variable: Home Assistant off, connected, then temporarily unreachable on a
test broker. Keep the same sound pack and Wi-Fi network. Record any other work
that occurred during the run, including updates or log collection.

## CPU, memory and writes

From the repository root on the workstation, run this once per sample. Change
only the output filename between runs. Discard output on a nonzero exit.

```sh
ssh nabos@nabaztag.local 'bash -s -- 120' < image/measure-runtime.sh > idle-ha-off-1.txt
```

The collector streams results to the workstation. It uses two samples of
systemd service counters divided by actual elapsed uptime. CPU is a percentage
of one core. Memory is the final cgroup charge in bytes, not RSS or a peak.
Writes are whole-card Linux block sectors multiplied by 512, not NAND wear or
per-service writes. Missing accounting data invalidates the run. A service
restart invalidates the CPU delta even if the second counter is larger.

## Polling and response time

Measure bus traffic in a **separate** run because monitoring has overhead.
In an SSH shell, count only the three argument-free method calls below.
Use separate samples for each; count all callers, not just `nabos`. This is a
proxy for polling cost, not a count of all D-Bus messages. Do not record bodies.

```bash
set -o pipefail
for method in DeviceCore1.System.Clock DeviceCore1.Config.Read NabHardware1.CheckControl; do
    match="type=method_call,interface=io.github.guilhem.${method%.*},member=${method##*.}"
    printf '%s: ' "$method"
    { sudo -n timeout -s INT 120 busctl --system --json=short --match="$match" monitor || test "$?" = 124; } |
        awk 'END { print NR, "calls in 120 seconds" }' || break
done
```

For button latency, use a camera with a known frame rate and a fixed setup.
With voice control off and the rabbit asleep, film the button and ears in one shot. Measure from
button release after one short click to the first visible wake movement.
Restore sleep between trials and wait for the motors to stop. Repeat at least
20 times per profile. Convert frame differences to milliseconds using the
recorded frame rate; report the resolution and missed responses separately.
This measures perceived latency, including gesture recognition and mechanics.

## Record the result

For each profile report all raw sample values, median CPU and memory per unit,
bytes written per minute, calls per second by method, and button median, p95
and missed count. Attach only the aggregate counters and the test conditions to
[issue #73](https://github.com/guilhem/nabos/issues/73). If polling is material,
compare a candidate on the same board under the same conditions, including
service restart and loss of D-Bus ownership, before replacing periodic checks.
