// SPDX-License-Identifier: GPL-2.0-only
/* Diagnostic data only. A missing provision marker or any MMC error disables
 * writes for this boot. Nothing in this file selects a slot or saves the env.
 */
#include <asm/cache.h>
#include <blk.h>
#include <command.h>
#include <div64.h>
#include <env.h>
#include <iomux.h>
#include <mmc.h>
#include <stdio_dev.h>
#include <string.h>
#include <time.h>
#include <u-boot/crc.h>
#include <boot-log-layout.h>
#include <nabos-boot-log.h>

enum { STEP = 1, MESSAGE, ERROR };
enum {
	BLOCK_SIZE = NABOS_BOOT_LOG_SECTOR_SIZE,
	START_BLOCK = NABOS_BOOT_LOG_OFFSET / BLOCK_SIZE,
	RING_SIZE = NABOS_BOOT_LOG_SIZE / BLOCK_SIZE - 1,
	ATTEMPT_LIMIT = 64,
	SCAN_BLOCKS = 32,
};

struct log_record {
	char magic[4];
	__le32 crc;
	__le64 seq;
	__le64 attempt;
	__le32 elapsed_ms;
	__le32 err;
	__le16 length;
	u8 type;
	char slot;
	char stage[32];
	char message[444];
};

_Static_assert(sizeof(struct log_record) == BLOCK_SIZE, "Boot record size");
static const char provision[BLOCK_SIZE] = NABOS_BOOT_LOG_MAGIC;
static struct log_record buffer[SCAN_BLOCKS] __aligned(ARCH_DMA_MINALIGN);
static struct blk_desc *disk;
static u64 sequence, attempt;
static ulong started;
static char slot;
static bool initialized, paused, busy, truncated;
static unsigned int written;

/* Console callbacks only buffer RAM. The SD driver can itself print. */
static char line[445], console_text[445];
static char console_stage[32] = "autoboot";
static size_t line_used, text_used;
static bool line_overflow, console_overflow;

static unsigned int sector(u64 seq)
{
	u64 dividend = seq - 1;

	return 1 + do_div(dividend, RING_SIZE);
}

static u32 record_crc(const struct log_record *record)
{
	const u8 *p = (const u8 *)record;

	return crc32(0, p + 8, BLOCK_SIZE - 8);
}

static bool usable_disk(void)
{
	return disk && !disk->hwpart && disk->blksz == BLOCK_SIZE &&
	       disk->lba >= START_BLOCK + 1 + RING_SIZE;
}

static void append(u8 type, const char *stage, const char *message, u32 err)
{
	struct log_record *rec = buffer;
	size_t len = min(strlen(message), sizeof(rec->message));

	if (!usable_disk()) {
		disk = NULL;
		return;
	}
	if (paused || written >= ATTEMPT_LIMIT)
		return;
	if (sequence == ~(u64)0) {
		disk = NULL;
		return;
	}
	memset(rec, 0, sizeof(*rec));
	memcpy(rec->magic, "NBL1", 4);
	rec->seq = cpu_to_le64(sequence + 1);
	rec->attempt = cpu_to_le64(attempt);
	rec->elapsed_ms = cpu_to_le32(get_timer(started));
	rec->err = cpu_to_le32(err);
	rec->length = cpu_to_le16(len);
	rec->type = type;
	rec->slot = slot;
	strlcpy(rec->stage, stage, sizeof(rec->stage));
	memcpy(rec->message, message, len);
	rec->crc = cpu_to_le32(record_crc(rec));

	busy = true;
	if (blk_dwrite(disk, START_BLOCK + sector(sequence + 1), 1, rec) != 1)
		disk = NULL;
	else {
		sequence++;
		written++;
	}
	busy = false;
}

static void report_truncation(void)
{
	if (!truncated) {
		append(MESSAGE, "truncated", "Boot output truncated", 0);
		truncated = true;
	}
}

static void finish_line(void)
{
	if (!line_used && !line_overflow)
		return;
	line[line_used] = 0;
	/* The slot script prints Linux's entire command line on the serial port. */
	if (!strstr(line, "booting slot ") && !strstr(line, "bootargs=")) {
		if (line_overflow || text_used + line_used + !!text_used > sizeof(console_text) - 1)
			console_overflow = true;
		else {
			if (text_used)
				console_text[text_used++] = '\n';
			memcpy(console_text + text_used, line, line_used);
			text_used += line_used;
		}
	}
	line_used = 0;
	line_overflow = false;
}

static void capture_char(struct stdio_dev *dev, const char c)
{
	if (!disk || busy || c == '\r')
		return;
	if (c == '\n')
		finish_line();
	else if ((unsigned char)c >= ' ' && (unsigned char)c <= '~') {
		if (line_used < sizeof(line) - 1)
			line[line_used++] = c;
		else
			line_overflow = true;
	}
}

static void capture_string(struct stdio_dev *dev, const char *s)
{
	while (*s)
		capture_char(dev, *s++);
}

static void enable_console(void)
{
	struct stdio_dev tee = {
		.name = "naboslog", .flags = DEV_FLAGS_OUTPUT,
		.putc = capture_char, .puts = capture_string,
	};
	char names[192];
	int fd;

	if (stdio_register(&tee))
		return;
	for (fd = stdout; fd <= stderr; fd++) {
		size_t len = 0;
		int i;
		struct stdio_dev *dev;

		for_each_console_dev(i, fd, dev) {
			if (len + strlen(dev->name) + 1 + sizeof(tee.name) >= sizeof(names))
				break;
			strcpy(names + len, dev->name);
			len += strlen(dev->name);
			names[len++] = ',';
		}
		if (i == cd_count[fd] && len) {
			strcpy(names + len, tee.name);
			iomux_doenv(fd, names);
		}
	}
}

static void flush_console(void)
{
	finish_line();
	if (text_used) {
		console_text[text_used] = 0;
		if (written < ATTEMPT_LIMIT - 8)
			append(MESSAGE, console_stage, console_text, 0);
		else
			console_overflow = true;
	}
	if (console_overflow)
		report_truncation();
	text_used = 0;
	console_overflow = false;
}

static void event(u8 type, const char *stage, const char *msg, u32 err)
{
	size_t len = strlen(stage);

	if (!disk || paused || !len || len >= sizeof(buffer[0].stage) ||
	    strspn(stage, "abcdefghijklmnopqrstuvwxyz0123456789-") != len)
		return;
	flush_console();
	if (strlen(msg) > sizeof(buffer[0].message))
		report_truncation();
	/* Late errors and the handoff must survive verbose scripts. */
	if (written >= ATTEMPT_LIMIT - 4 && type != ERROR &&
	    strcmp(stage, "recovery-handoff") && strcmp(stage, "kernel-handoff"))
		report_truncation();
	else {
		append(type, stage, msg, err);
		if (type == STEP)
			strlcpy(console_stage, stage, sizeof(console_stage));
	}
}

void nabos_boot_log_begin(void)
{
	struct mmc *mmc;
	unsigned int first, i;

	if (initialized)
		return;
	initialized = true;
	env_set("nabos_attempt", NULL);
	started = get_timer(0);
	mmc = find_mmc_device(CONFIG_ENV_MMC_DEVICE_INDEX);
	if (!mmc || mmc_init(mmc))
		return;
	disk = mmc_get_blk_desc(mmc);
	if (!usable_disk() || blk_dread(disk, START_BLOCK, 1, buffer) != 1 ||
	    memcmp(buffer, provision, sizeof(provision)))
		goto disable;
	for (first = 1; first <= RING_SIZE; first += SCAN_BLOCKS) {
		unsigned int n = min_t(unsigned int, SCAN_BLOCKS, 1 + RING_SIZE - first);

		if (blk_dread(disk, START_BLOCK + first, n, buffer) != n)
			goto disable;
		for (i = 0; i < n; i++) {
			struct log_record *rec = &buffer[i];
			u64 seq = le64_to_cpu(rec->seq);

			if (seq > sequence && !memcmp(rec->magic, "NBL1", 4) &&
			    sector(seq) == first + i && le32_to_cpu(rec->crc) == record_crc(rec))
				sequence = seq;
		}
	}
	if (sequence == ~(u64)0)
		goto disable;
	attempt = sequence + 1;
	append(STEP, "autoboot", "Starting boot command", 0);
	if (disk)
		enable_console();
	return;
disable:
	disk = NULL;
}

void nabos_boot_log_slot(const char *name)
{
	if (name && (!strcmp(name, "A") || !strcmp(name, "B")))
		slot = *name;
}

void nabos_boot_log_slot_saved(unsigned long remaining)
{
	char message[64];

	snprintf(message, sizeof(message), "Slot selected with %lu tries remaining", remaining);
	event(STEP, "slot-selected", message, 0);
}

void nabos_boot_log_step(const char *stage)
{
	event(STEP, stage, "", 0);
}

void nabos_boot_log_error(const char *stage, int ret)
{
	event(ERROR, stage, "", ret < 0 ? -(u32)ret : 0);
}

static int do_nabos_log(struct cmd_tbl *cmdtp, int flag, int argc, char *const argv[])
{
	const char *action = argc > 1 ? argv[1] : "";

	if (!strcmp(action, "begin"))
		nabos_boot_log_begin();
	else if (!strcmp(action, "attach")) {
		char id[24];

		snprintf(id, sizeof(id), "%llu", (unsigned long long)attempt);
		env_set("nabos_attempt", disk ? id : NULL);
	} else if (!strcmp(action, "pause")) {
		if (disk && !paused)
			flush_console();
		paused = true;
	} else if (!strcmp(action, "resume")) {
		paused = false;
	} else if (argc >= 3) {
		const char *msg = argc == 4 ? argv[3] : "";

		if (!strcmp(action, "step"))
			event(STEP, argv[2], msg, 0);
		else if (!strcmp(action, "message"))
			event(MESSAGE, argv[2], msg, 0);
		else if (!strcmp(action, "error"))
			event(ERROR, argv[2], msg, 0);
	}
	return CMD_RET_SUCCESS;
}

U_BOOT_CMD(nabos_log, 4, 0, do_nabos_log, "record a boot diagnostic",
	   "begin|attach|pause|resume\n"
	   "nabos_log step|message|error <stage> [message]");
