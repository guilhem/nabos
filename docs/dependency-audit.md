# What ships in the two NabOS runtime closures?

Baseline: [Images run 47874997251](https://github.com/guilhem/nabos/actions/runs/47874997251), commit `ef113b25058916ab2991cc6718c01c02edcebdeb`, **before** externalizing sounds. Starting at the single `nixos-system-nabaztag-*` path in each cache report, we followed every `.narinfo` reference until no new nodes remained. Each path and NAR size was matched against the CI report. The linked graphs include every reachable node, its size and its immediate references, including self-references. These are deployed Nix store dependencies, not all *build-time* inputs or all files in the disk image.

| CI target | Runtime graph | Reference edges | Runtime NAR bytes | Selected build/cache paths / NAR bytes | Build job elapsed |
|---|---:|---:|---:|---:|---:|
| `zero-armv6` | [643 paths](audits/ci-47874997251-armv6.json) | 2,700 | 1,293,704,920 | 645 / 1,313,266,904 | 5m 13s |
| `zero2-arm64` | [677 paths](audits/ci-47874997251-arm64.json) | 2,894 | 2,043,259,280 | 679 / 2,063,913,872 | 6m 55s |

For comparison, the preceding [successful PR run](https://github.com/guilhem/nabos/actions/runs/47871890398) took 5m 01s and 5m 45s in the respective build jobs. These are hosted job times **with caches**, not cold builds or measurements of this change. Benchmark jobs were skipped. The cache reports attribute 543,938,893 and 772,420,484 compressed bytes to upstream-missing outputs in Cachix for the selected roots; those figures are neither runner download totals nor end-user update sizes.

## Findings and follow-ups

1. **Both systems:** `nabos-assets` is the largest individual output at 236.8 MiB NAR on each board (19.2% and 12.2% of their respective runtime totals). Both `system-path` and the `device-core` wrapper must cease referencing the old package; merely removing it from the interactive package list is insufficient. This change keeps choreographies and moves catalog sounds to persistent storage. Do not equate 236.8 MiB to compressed download savings or a reduction in the fixed-size A/B partition layout.
2. **Both systems:** `system-path → uboot-tools-only_defconfig → python3-3.14.10-env` is a real reference chain. The Python interpreter alone is 78.2 MiB on ARMv6 and 140.8 MiB on ARM64. Investigate keeping only the `fw_printenv` / `fw_setenv` runtime utilities and moving image-generation tools off-device. Compare the whole resulting closure: on ARM64 `mpv` also references Python, and references are shared. Require RAUC install, boot selection and rollback tests before removing anything.
3. **Zero 2:** Piper and Linux Voice Assistant both reference **another** Python, 3.13 (132.3 MiB), because of the ARM64 wheel ABI. LVA itself is 131.1 MiB and the Piper package is 45.7 MiB. A separate voice-enabled profile or aligned upstream wheels is worth measuring; deleting files from site-packages is not an ABI migration. Voice is already ARM64-only.
4. **Kernel:** the module outputs are 74.5 / 109.8 MiB. Any reduction should be board-specific and tested with Wi-Fi, sound, storage, both RFID readers, watchdog and recovery hardware. **Cross-build leakage:** the unqualified `glibc-2.44-57` is retained through the unqualified `bash-5.3p20` on both targets. Inspect references such as `etc-metadata.erofs` (ARMv6) and `pipewire → libcamera` (ARM64) before claiming it can be removed.

NAR sizes above are individual store-path sizes, not sums of transitive closures. Fixed partitions, duplicate slots, compression and files outside the Nix store affect shipped bytes independently.

## Reproduce or inspect the graph

For the historical run, download only the small cache-report artifact and fetch public metadata (no NAR payloads):

```sh
target=zero-armv6 # or zero2-arm64
work=$(mktemp -d)
gh run download 47874997251 --repo guilhem/nabos -n "nabos-cache-report-$target" -D "$work/report"
python3 image/audit-cache-closure.py "$work/report/cache-report-$target.json" "$work/graph.json" --metadata-cache "$work/narinfo"
jq -r '.paths | to_entries | sort_by(-.value.narSize)[:20][] | [.value.narSize,.key] | @tsv' "$work/graph.json"
```

Future image builds upload a separate `nabos-runtime-graph-<target>` artifact directly from `nix path-info --json --recursive` on the realized system path in the payload's `build.json`. That avoids relying on historical cache retention and does not require downloading a disk image. Use `image/benchmark.sh` to distinguish a cold build, a warm build, a version-only change and a nixpkgs update before choosing further CI optimizations.
