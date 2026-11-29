{ lib, pkgs, package, disk ? "/dev/mmcblk0", dataPartition ? "${disk}p4" }:
{
  systemd.services.nabos-boot-log = {
    description = "Import U-Boot boot attempts into the persistent journal";
    wantedBy = [ "multi-user.target" ];
    wants = [ "systemd-journal-flush.service" ];
    after = [ "systemd-journal-flush.service" ];
    unitConfig.ConditionPathIsMountPoint = "/data";
    path = [ pkgs.coreutils pkgs.util-linux pkgs.systemd package ];
    script = ''
      [ ! -e /data/.volatile ] || exit 0
      [ "$(findmnt -n -o SOURCE,FSTYPE --mountpoint /data)" = ${lib.escapeShellArg "${dataPartition} ext4"} ] || exit 0
      [ "$(findmnt -n -o FSTYPE --mountpoint /var/log/journal)" = ext4 ] || exit 0
      install -d -m 0700 /data/system/boot-logs
      status=0
      nabos-boot-log import ${lib.escapeShellArg disk} /data/system/boot-logs/uboot.cursor || status=$?
      nabos-boot-log linux || status=$?
      exit "$status"
    '';
    serviceConfig = {
      Type = "oneshot";
      TimeoutStartSec = "45s";
      NoNewPrivileges = true;
      ProtectSystem = "strict";
      ProtectHome = true;
      PrivateTmp = true;
      ReadWritePaths = [ "-/data/system" ];
      DevicePolicy = "closed";
      DeviceAllow = [ "${disk} r" ];
      RestrictAddressFamilies = [ "AF_UNIX" ];
      UMask = "0077";
    };
  };
}
