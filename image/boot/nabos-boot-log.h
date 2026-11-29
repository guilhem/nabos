// SPDX-License-Identifier: GPL-2.0-only
#ifndef NABOS_BOOT_LOG_H
#define NABOS_BOOT_LOG_H

#if CONFIG_IS_ENABLED(NABOS_BOOT_LOG)
void nabos_boot_log_begin(void);
void nabos_boot_log_slot(const char *slot);
void nabos_boot_log_slot_saved(unsigned long remaining);
void nabos_boot_log_step(const char *stage);
void nabos_boot_log_error(const char *stage, int ret);
#else
static inline void nabos_boot_log_begin(void) {}
static inline void nabos_boot_log_slot(const char *slot) {}
static inline void nabos_boot_log_slot_saved(unsigned long remaining) {}
static inline void nabos_boot_log_step(const char *stage) {}
static inline void nabos_boot_log_error(const char *stage, int ret) {}
#endif

#endif
