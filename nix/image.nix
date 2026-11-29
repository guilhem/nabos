{ pkgs, system, packages, target, board, version }:
let
  inherit (pkgs) lib;
  config = system.config;
  layout = import ./layout.nix;
  inherit (board) dtb;
  kernel = config.boot.kernelPackages.kernel;
  profiles = { unselected = config; } // lib.mapAttrs (_: specialisation: specialisation.configuration) config.specialisation;
  bootProfile = name: profile:
    let
      soundOverlay = {
        tagtagtag = "${packages.sound}/overlays/tagtagtag-sound.dtbo";
        makerfaire2018 = "${kernel}/dtbs/overlays/hifiberry-dac.dtbo";
      }.${name} or null;
      dtdir = "files/boot/profiles/${name}";
    in
    ''
      mkdir -p ${dtdir}
      dtbfile=$(find ${profile.hardware.deviceTree.package} -name '${dtb}' -print)
      test -f "$dtbfile"
      ${if soundOverlay == null then ''
        cp "$dtbfile" ${dtdir}/dtb
      '' else ''
        ${pkgs.dtc}/bin/fdtoverlay -i "$dtbfile" -o ${dtdir}/dtb ${soundOverlay}
      ''}
      node=$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb /__symbols__ i2c1)
      test "$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb "$node" status)" = ${if name == "tagtagtag" then "okay" else "disabled"}
      node=$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb /__symbols__ sound)
      test "$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb "$node" status)" = ${if soundOverlay == null then "disabled" else "okay"}
      ${lib.optionalString (name == "makerfaire2018") ''
        test "$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb "$node" compatible)" = hifiberry,hifiberry-dac
        grep -qF 'Chifiberry,hifiberry-dac ' ${lib.getOutput "modules" kernel}/lib/modules/*/modules.alias
      ''}
      for symbol in uart0 fb vchiq usb cam1_reg cam_dummy_reg; do
        node=$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb /__symbols__ "$symbol")
        test "$(${pkgs.dtc}/bin/fdtget ${dtdir}/dtb "$node" status)" = disabled
      done
      cp ${profile.system.build.initialRamdisk}/initrd ${dtdir}/initrd
      printf 'nabos_init=%s\nnabos_kernel_params=%s\n' \
        '${profile.system.build.toplevel}/init' '${lib.concatStringsSep " " profile.boot.kernelParams}' > ${dtdir}/init
      ${lib.optionalString (name == "tagtagtag") ''
        # A downgrade also restores the old FAT script, which applies sound at boot.
        ln ${dtdir}/init ${dtdir}/initrd files/boot/
        mkdir -p files/boot/{dtb,overlays}
        cp "$dtbfile" files/boot/dtb/${dtb}
        cp ${soundOverlay} files/boot/overlays/tagtagtag-sound.dtbo
      ''}
    '';
  recovery = import ./recovery.nix { pkgs = system.pkgs; nativePkgs = pkgs; inherit kernel packages; };
  # Runtime references omit headers and native helpers needed on a fresh builder.
  cacheRoots = lib.unique ([ config.system.build.toplevel packages.uboot kernel.dev
    pkgs.gtk4.dev pkgs.gobject-introspection.dev pkgs.go_1_27 ]
    # Profile collisions can discard references to outputs it still must build.
    ++ lib.concatMap (entry: entry.paths) config.system.path.chosenOutputs
    # The compressed initrd discards its references, including generated udev rules.
    ++ [ recovery (pkgs.closureInfo {
      rootPaths = map (entry: entry.source) (lib.filter (entry: entry.enable &&
        !(lib.elem entry.source config.boot.initrd.systemd.suppressedStorePaths))
        config.boot.initrd.systemd.storePaths);
    }) ]);
  bootScript = pkgs.writeText "nabos-boot.cmd" (builtins.readFile ../image/boot/boot.cmd);
  slotScript = pkgs.writeText "nabos-slot.cmd" (builtins.readFile ../image/boot/slot.cmd);
  rootfs = pkgs.callPackage (pkgs.path + "/nixos/lib/make-ext4-fs.nix") {
    storePaths = [ config.system.build.toplevel ];
    volumeLabel = "nabos-root";
    populateImageCommands = ''
      mkdir -p files/{boot,etc/nixos,data,var,tmp,run,proc,sys,dev,bin,usr/bin,usr/share/nabos}
      ln -s ${config.system.build.toplevel}/init files/init
      ln -s ${system.pkgs.bash}/bin/sh files/bin/sh
      ln -s ${system.pkgs.coreutils}/bin/env files/usr/bin/env
      cp ${kernel}/${kernel.target} files/boot/kernel
      ${pkgs.ubootTools}/bin/mkimage -A arm -T script -C none -n 'NabOS native RAUC slot' -d ${slotScript} files/boot/boot.scr
      ${lib.concatStringsSep "\n" (lib.mapAttrsToList bootProfile profiles)}
      chmod 1777 files/tmp
    '';
  };
in
pkgs.runCommand "nabos-nixos-${target}-${version}" {
  nativeBuildInputs = with pkgs; [ e2fsprogs dosfstools mtools ubootTools jq ];
  passthru = { inherit rootfs bootScript cacheRoots recovery; systemClosure = config.system.build.toplevel; };
} ''
  mkdir -p $out boot
  cp --reflink=auto --sparse=always ${rootfs} $out/rootfs.ext4
  chmod u+w $out/rootfs.ext4
  test $(stat -c %s $out/rootfs.ext4) -le ${toString layout.root_size}
  truncate -s ${toString layout.root_size} $out/rootfs.ext4
  resize2fs $out/rootfs.ext4
  cp ${pkgs.raspberrypifw}/share/raspberrypi/boot/{bootcode.bin,start*.elf,fixup*.dat,LICENCE.broadcom} boot/
  find ${kernel}/dtbs -name '*.dtb' -exec cp '{}' boot/ \;
  cp ${packages.uboot}/u-boot.bin boot/
  cp ${../image/boot/config.txt} boot/config.txt
  mkdir boot/recovery
  cp ${kernel}/${kernel.target} boot/recovery/kernel
  cp ${recovery}/initrd boot/recovery/initrd
  dtbfile=$(find ${config.hardware.deviceTree.package} -name '${dtb}' -print)
  cp "$dtbfile" boot/recovery/${dtb}
  sed -e 's/@TARGET@/${target}/g' -e 's/@DTB@/${dtb}/g' ${../image/boot/boot.env.in} > boot/boot.env
  mkimage -A arm -T script -C none -n 'NabOS NixOS RAUC A/B' -d ${bootScript} boot/boot.scr
  truncate -s ${toString layout.boot_size} $out/boot.vfat
  mkfs.vfat -F32 -n NABOSBOOT $out/boot.vfat
  mcopy -i $out/boot.vfat -s boot/* ::
  cat ${../image/boot/uboot.env} ${../image/boot/layout.env} > uboot.env
  mkenvimage -r -s ${toString layout.env_size} -o $out/uboot.env uboot.env
  cp ${bootScript} $out/boot.cmd
  cp ${config.system.build.toplevel}/kernel-params $out/kernel-params
  jq -n --arg target '${target}' --arg version '${version}' --arg kernel '${kernel.modDirVersion}' \
    --arg system '${config.system.build.toplevel}' --arg initrd '${config.system.build.initialRamdisk}' \
    '{target:$target,version:$version,kernel:$kernel,system:$system,initrd:$initrd,hardware_validated:false}' > $out/build.json
''
