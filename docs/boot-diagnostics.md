# Diagnose a failed NabOS boot

NixOS images save startup logs on the shared `/data` partition so they can be
read after an A/B rollback. Installing an image with this support is required;
it cannot recover journals lost during earlier boots.

See [head-button recovery](recovery.md) for manual rollback and factory reset.
Factory reset erases these logs along with all other user data.

## Read the logs after rollback

Connect to the working slot using the existing SSH account. The structured
U-Boot history includes attempts that failed before Linux started. Find both
failed and successful attempts for a slot, or inspect one attempt by its ID.

```sh
sudo journalctl -t nabos-uboot NABOS_SLOT=B -o verbose
sudo journalctl -t nabos-uboot NABOS_ATTEMPT=42 -o verbose
sudo journalctl -t nabos-uboot NABOS_EVENT=error
```

Read `NABOS_STAGE` for the operation, `NABOS_EVENT` for the entry type and
`ERRNO` for the error code when the command provides one. `NABOS_SEQ` gives
the order of U-Boot entries. The `kernel-handoff` step precedes the watchdog
and the kernel command. The `linux-reached` entry confirms that Linux reached
the importer, and the initrd file records the same attempt as
`uboot_attempt`. A last step with no later result can locate an interruption.
Entries imported from a previous attempt have the Linux importer's
`_BOOT_ID`. Use `NABOS_ATTEMPT` to correlate them.

An older fallback slot can provide the raw region over SSH. With the
`nabos-boot-log` executable from a current build, decode the region as a sparse
card image on your workstation. The sample commands write a new local
`boot-log.img` in the current directory.

```sh
ssh nabaztag 'sudo dd if=/dev/mmcblk0 bs=1M skip=3 count=1 status=none' > boot-log-region.bin
dd if=boot-log-region.bin of=boot-log.img bs=1M seek=3 conv=sparse
nabos-boot-log dump boot-log.img
```

The plain-text initrd logs can be read from either native RAUC slot:

```sh
sudo cat /data/system/boot-logs/slot-A.initrd.log
sudo cat /data/system/boot-logs/slot-B.initrd.log
```

Each file describes the most recent captured attempt for that slot and includes
the boot ID and kernel command line. A file may be absent if that slot has not
booted with diagnostic support.

The main system uses the standard systemd journal:

```sh
sudo journalctl --directory=/data/system/journal --list-boots
```

Copy the failed boot's ID from that list, then replace `BOOT_ID` below:

```sh
sudo journalctl --directory=/data/system/journal --boot=BOOT_ID --no-pager
sudo journalctl --directory=/data/system/journal --boot=BOOT_ID --no-pager \
  -u wpa_supplicant -u NetworkManager -u device-core -u nab-hardware \
  -u nabos -u nabos-health -u user@1004
```

To inspect journals off the device, copy the journal directory to a Linux
computer with a recent systemd and use the same `--directory` commands there. The text initrd logs do not need systemd.
Logs are private diagnostic data; inspect them before sharing them.

## Diagnose setup from the web interface

Expand **Diagnostic** at the bottom of the Wi-Fi or first-password page,
or at the bottom of any page after signing in. Choose **Consulter le journal
système** to open a plain-text snapshot of all
messages still held by journald, newest first, across services and boots.
Reload to see new messages.
It works as soon as the web interface is reachable, including when DeviceCore
is unavailable. Future services that write to journald appear automatically.
Choose **Télécharger le journal complet (JSONL)** to keep every journal field,
including U-Boot's slot, stage and error code. Each line in the file represents
one entry.

On a fresh installation, anyone who can reach the setup interface can also
read the journal, including on the home network. Once set, the administrator
password protects the journal even if the rabbit reopens its hotspot.
If you reset a password, NabOS recovers damaged settings, or an older
installation's setup state is unknown, set a password and sign in to read the
retained journal.
If the first password is both created and reset entirely on an older slot
while this installation is still marked fresh, its setup journal stays accessible.
Messages can contain network names, addresses and other private data. Review
them before posting an excerpt to a public issue.

For a short report you can paste directly into an issue, use **Copier le diagnostic**
in the same menu on the Wi-Fi, first-password or Settings page. It includes the current state
and the last 48 shareable setup events from this NabOS service instance. Times
are relative to Linux startup. If hotspot discovery is slow, also note when
your phone first listed the hotspot. NabOS records when it observed the hotspot.

```sh
sudo journalctl -b -u nabos.service --grep='setup diagnostic' -o short-monotonic
```

## Collection and recovery boundaries

U-Boot keeps a bounded history in the 1 MiB reserved region before the FAT
boot banks. At up to 64 sectors per attempt, it holds at least 31 complete
maximum-size attempts before rotating. Linux imports from the region after
mounting persistent data. The importer tracks the last synchronized event on
`/data`. Factory reset clears the recognized region along with the persistent
journal.

The history starts when U-Boot can open the diagnostic region on the SD card.
Console messages are buffered until the next recorded step or error. A hang or
power cut can lose pending messages or the latest sector. Diagnostics stop for
the current attempt on SD write failure. An older image can read the reserved
region as shown above. A card with an occupied, unrecognized region continues
booting with the pre-existing Linux diagnostics.

The initrd collector starts asynchronously after the existing persistence code
has mounted writable `/data`. It saves the buffered early journal and follows
new entries. Its two files are capped at 4 MiB each and are replaced on the next
captured attempt of the same slot. The runtime journal targets 32 MiB, uses
4 MiB files, reserves 64 MiB of free space, and syncs every five seconds.
Journal size limits allow filesystem and active-file overhead.

Collection is optional: it does not add a boot-health condition or a required
service. U-Boot still consumes three unconfirmed attempts; only the existing
local health checks can mark a RAUC slot good. The persistence failure action
remains `reboot-force`. Logging does not change the partition layout, application
data, Wi-Fi profiles, SSH keys, or fallback slot.

Failures before `/data` becomes writable cannot be saved on that partition.
Volatile fallback data is not a durable log destination. An abrupt power cut or
forced reboot can lose the final messages; a full or faulty card can prevent
collection. Process timeouts cannot interrupt a kernel stalled on SD I/O.
The collector's size cap can also omit later initrd messages.

## Wi-Fi configuration

NetworkManager continues to own the saved Wi-Fi profiles and configures
`wpa_supplicant` through D-Bus. WPA uses the NixOS-generated configuration with
`update_config=0`, avoiding creation or modification of an imperative
configuration under immutable `/etc`. The upstream service confinement stays
enabled.

The VM checks exercise read-only filesystems and effective systemd units.
Physical Wi-Fi, SD failures and native RAUC rollback on both Raspberry Pi models
still require hardware qualification.
