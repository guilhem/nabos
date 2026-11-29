package bootlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/guilhem/nabos/services/internal/config"
)

type Journal interface {
	Seen([]Record) (map[uint64]bool, error)
	Send(Record, string) error
	Sync() error
}

func (snap Snapshot) Import(path string, journal Journal) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock boot log cursor directory: %w", err)
	}
	cursor, err := readCursor(path)
	if err != nil {
		return err
	}
	records := snap.Records
	for len(records) != 0 && records[0].Sequence <= cursor {
		records = records[1:]
	}
	if len(records) == 0 {
		if cursor != 0 && (len(snap.Records) == 0 || snap.Records[len(snap.Records)-1].Sequence < cursor) {
			return errors.New("boot log cursor is ahead of the retained log")
		}
		if cursor == 0 && snap.Corrupt != 0 {
			return errors.New("boot log contains invalid sectors and no readable records")
		}
		return nil
	}
	seen, err := journal.Seen(records)
	if err != nil {
		return err
	}
	for _, record := range records {
		if !seen[record.Sequence] {
			if err := journal.Send(record, "uboot"); err != nil {
				return err
			}
		}
	}
	for _, diagnostic := range snap.diagnostics(cursor) {
		record := Record{Type: diagnostic.Type, Stage: diagnostic.Stage, Message: diagnostic.Message}
		if err := journal.Send(record, "uboot"); err != nil {
			return err
		}
	}
	if err := journal.Sync(); err != nil {
		return err
	}
	// A successful datagram write does not guarantee that journald kept it.
	seen, err = journal.Seen(records)
	if err != nil {
		return err
	}
	for _, record := range records {
		if !seen[record.Sequence] {
			return fmt.Errorf("journald did not retain boot log sequence %d", record.Sequence)
		}
	}
	return config.WriteFile(path, []byte(strconv.FormatUint(records[len(records)-1].Sequence, 10)+"\n"))
}

func readCursor(path string) (uint64, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cursor, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, errors.New("invalid boot log cursor")
	}
	return cursor, nil
}

// Linux reports milestones reached after the bootloader handed control to Linux.
func Linux(cmdline, state string, journal Journal) error {
	var attempt, slot string
	var haveAttempt bool
	for _, arg := range strings.Fields(cmdline) {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "nabos.boot_attempt":
			if haveAttempt {
				return errors.New("duplicate boot attempt on kernel command line")
			}
			haveAttempt = true
			attempt = value
		case "rauc.slot":
			slot = value
		}
	}
	if !haveAttempt {
		return nil
	}
	id, err := strconv.ParseUint(attempt, 10, 64)
	if err != nil || id == 0 || (slot != "A" && slot != "B") {
		return errors.New("invalid boot attempt or slot on kernel command line")
	}
	record := Record{
		Attempt: id, Slot: slot, Type: "step", Stage: "linux-reached",
		Message: "Linux started",
	}
	if state != "" {
		record.Stage = "linux-health"
		record.Message = "Linux boot health: " + state
		switch state {
		case "unhealthy":
			record.Type = "error"
		case "unconfirmed":
			record.Type = "diagnostic"
		}
	}
	return journal.Send(record, "linux")
}
