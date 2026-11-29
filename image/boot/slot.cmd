# Native BOOTMETH_RAUC supplies devtype, devnum, distro_rootpart and raucargs.
setenv nabos_part ${distro_rootpart}
setenv nabos_slot
if test "${distro_rootpart}" = "${nabos_root_a_part}"; then setenv nabos_slot A; fi
if test "${distro_rootpart}" = "${nabos_root_b_part}"; then setenv nabos_slot B; fi
if test -n "${nabos_slot}" && test "${devtype}" = mmc && test "${devnum}" = 0; then
    run nabos_load
    if test "${nabos_valid}" = 1 && run nabos_overlays && run nabos_fixup; then
        setenv bootargs "${nabos_kernel_params} root=/dev/mmcblk${devnum}p${distro_rootpart} init=${nabos_init} ${raucargs} quiet"
        nabos_log attach
        if test -n "${nabos_attempt}"; then
            setenv bootargs "${bootargs} nabos.boot_attempt=${nabos_attempt}"
        fi
        echo "nabos: booting slot ${nabos_slot}: ${bootargs}"
        # BCM2835 permits just under 16s before Linux's first ping; Linux feeds
        # until systemd opens it (300s), covering rootwait and stuck initrds.
        nabos_log step prepare-watchdog
        if nabos_led off && wdt dev watchdog@7e100000; then
            nabos_log step kernel-handoff "Artifacts ready, starting watchdog and kernel"
            nabos_log pause
            if wdt start 15999; then
                if test "${nabos_target}" = zero2-arm64; then
                    booti ${kernel_addr_r} ${nabos_ramdisk} ${fdt_addr_r}
                else
                    bootz ${kernel_addr_r} ${nabos_ramdisk} ${fdt_addr_r}
                fi
                if wdt stop; then nabos_log resume; fi
                nabos_log error kernel-handoff "Kernel command returned to U-Boot"
            else
                if wdt stop; then nabos_log resume; fi
                nabos_log error prepare-watchdog "Could not start the watchdog"
                echo "nabos: cannot arm watchdog"
            fi
        else
            nabos_log error prepare-watchdog "Could not prepare the watchdog"
            echo "nabos: cannot arm watchdog"
        fi
    fi
fi
echo "nabos: slot ${nabos_slot} did not boot"
