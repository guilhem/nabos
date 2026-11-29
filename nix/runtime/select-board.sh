#!/bin/sh
# Called by the two root-owned board selection units on a neutral boot.
set -eu

[ "${NABOS_BOARD_PROFILE:-}" = unselected ] && [ "$#" = 1 ] || exit 1
case $1 in tagtagtag|makerfaire2018) ;; *) exit 1 ;; esac

# Serialize both units' compare-and-set. Each fw tool also locks the
# environment against other writers (including RAUC) during its own operation.
exec 9>"${RUNTIME_DIRECTORY:-/run/nabos-board-selection}/lock"
flock -x 9
current=$(fw_printenv -n NABOS_BOARD_PROFILE 2>&1) || exit 1
case $current in
	"$1") exit 0 ;;
	unselected) ;;
	*) echo "Board profile is missing, invalid or already selected" >&2; exit 1 ;;
esac

# fw_setenv can report an fsync error while returning success.
errors=$(fw_setenv NABOS_BOARD_PROFILE "$1" 2>&1) || { echo "$errors" >&2; exit 1; }
[ -z "$errors" ] || { echo "$errors" >&2; exit 1; }
current=$(fw_printenv -n NABOS_BOARD_PROFILE 2>&1) || exit 1
[ "$current" = "$1" ]
