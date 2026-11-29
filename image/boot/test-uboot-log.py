#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-2.0-only
"""Read boot records written by independent instances of the actual sandbox."""
from pathlib import Path
import json
import struct
import subprocess
import sys
import tempfile
import zlib

BLOCK = 512
COUNT = 2047


def records(image, start):
    events = []
    for i in range(COUNT):
        offset = start + (1 + i) * BLOCK
        sector = image[offset:offset + BLOCK]
        if sector[:4] != b"NBL1":
            continue
        checksum, seq, attempt, ms, errno, length, kind, slot = struct.unpack_from(
            "<IQQIIHBB", sector, 4)
        assert checksum == zlib.crc32(sector[8:])
        assert i == (seq - 1) % COUNT and 0 < attempt <= seq and length <= 444
        stage = sector[36:68].split(b"\0", 1)[0].decode("ascii")
        message = sector[68:68 + length].decode("ascii")
        events.append((seq, attempt, kind, stage, message))
    return sorted(events)


def main():
    binary, dtc, layout = (Path(x).resolve() for x in sys.argv[1:])
    cfg = json.loads(layout.read_text())
    start = cfg["boot_log_offset"]
    magic = cfg["boot_log_magic"].encode()
    assert cfg["boot_log_size"] == (COUNT + 1) * BLOCK
    with tempfile.TemporaryDirectory(prefix="boot-history-", dir=".") as work:
        cwd = Path(work).resolve()
        control = cwd / "control.dtb"
        subprocess.run([dtc, "-I", "dts", "-O", "dtb", "-o", control, "-"],
                       input=b'''/dts-v1/;
               / { binman {}; aliases { mmc0 = &mmc; };
                   config { u-boot,mmc-env-offset = <0x100000>;
                            u-boot,mmc-env-offset-redundant = <0x200000>; };
                   mmc: mmc { compatible = "sandbox,mmc"; filename = "card.img"; }; };''',
                       check=True)
        card = cwd / "card.img"
        initial = bytearray(start + (COUNT + 2) * BLOCK)
        initial[start - BLOCK:start] = b"A" * BLOCK
        initial[-BLOCK:] = b"Z" * BLOCK
        initial[start:start + len(magic)] = magic
        initial[start + BLOCK - 1] = 1  # correct prefix, foreign header
        card.write_bytes(initial)

        def run(command):
            result = subprocess.run([binary, "-d", control, "-c", command], cwd=cwd,
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                    timeout=30, check=True)
            assert "test-failed" not in result.stdout, result.stdout
            assert "test-passed" in result.stdout, result.stdout

        run("setenv nabos_attempt stale; nabos_log begin; nabos_log attach; "
            'if test -z "${nabos_attempt}"; then echo test-passed; else echo test-failed; fi')
        assert card.read_bytes() == initial
        initial[start + BLOCK - 1] = 0
        card.write_bytes(initial)

        run("nabos_log begin; nabos_log begin; echo Console-first; "
            "echo 'nabos: booting slot B: private-bootargs'; nabos_log step load-kernel; "
            "echo Console-at-kernel; nabos_log pause; nabos_log error paused; nabos_log resume; "
            "nabos_log error failed 'kernel unreadable'; nabos_log attach; "
            'if test "${nabos_attempt}" = 1; then echo test-passed; else echo test-failed; fi')
        first = records(card.read_bytes(), start)
        assert [e[3] for e in first] == ["autoboot", "autoboot", "load-kernel", "load-kernel", "failed"], first
        assert first[1][4] == "Console-first" and first[3][4] == "Console-at-kernel"
        assert first[-1][4] == "kernel unreadable"
        assert first[-1][2] == 3 and {e[1] for e in first} == {1}

        run("nabos_log begin; nabos_log attach; nabos_log step kernel-handoff; "
            f'if test "${{nabos_attempt}}" = {first[-1][0] + 1}; then echo test-passed; '
            'else echo test-failed; fi')
        data = card.read_bytes()
        second = records(data, start)
        assert second[:len(first)] == first and second[-1][3] == "kernel-handoff"
        assert data[:start + BLOCK] == initial[:start + BLOCK] and data[-BLOCK:] == initial[-BLOCK:]

        # Place a valid record in the final sector and a torn record at the start.
        # The following boot must wrap around while retaining the previous attempt.
        data = bytearray(initial)
        old = bytearray(card.read_bytes()[start+BLOCK:start+2*BLOCK])
        struct.pack_into("<QQ", old, 8, COUNT, COUNT)
        struct.pack_into("<I", old, 4, zlib.crc32(old[8:]))
        data[start + COUNT*BLOCK:start + (COUNT+1)*BLOCK] = old
        data[start+BLOCK:start+2*BLOCK] = old
        data[start+BLOCK + 4] ^= 0xff
        card.write_bytes(data)
        cmd = "; ".join(["nabos_log message noisy test"] * 74)
        run("nabos_log begin; " + cmd + "; nabos_log step kernel-handoff; "
            "nabos_log error kernel-return; echo test-passed")
        last = records(card.read_bytes(), start)
        attempt = [e for e in last if e[1] == COUNT + 1]
        assert len(attempt) <= 64 and attempt[0][3] == "autoboot", last
        assert sum(e[3] == "truncated" for e in attempt) == 1
        assert [e[3] for e in attempt[-2:]] == ["kernel-handoff", "kernel-return"]
    print("PASS: persistent boot events, console capture, torn record, wrap and attempt budget")


if __name__ == "__main__":
    main()
