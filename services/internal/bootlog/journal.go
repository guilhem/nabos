package bootlog

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const journalIdentifier = "nabos-uboot"

type NativeJournal struct {
	ctx  context.Context
	conn *net.UnixConn
}

func NewJournal(ctx context.Context) *NativeJournal {
	return &NativeJournal{ctx: ctx}
}

func (journal *NativeJournal) Close() {
	if journal.conn != nil {
		_ = journal.conn.Close()
	}
}

func (journal *NativeJournal) Seen(records []Record) (map[uint64]bool, error) {
	args := []string{"--directory=/var/log/journal", "--quiet", "--no-pager", "--output=json", "--output-fields=NABOS_SEQ",
		"SYSLOG_IDENTIFIER=" + journalIdentifier, "NABOS_SOURCE=uboot", "_UID=0"}
	for _, record := range records {
		args = append(args, "NABOS_SEQ="+strconv.FormatUint(record.Sequence, 10))
	}
	raw, err := journal.command(args...)
	if err != nil {
		return nil, err
	}
	seen := make(map[uint64]bool)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var entry struct {
			Sequence string `json:"NABOS_SEQ"`
		}
		if err := decoder.Decode(&entry); errors.Is(err, io.EOF) {
			return seen, nil
		} else if err != nil {
			return nil, fmt.Errorf("read imported boot log sequences: %w", err)
		}
		sequence, err := strconv.ParseUint(entry.Sequence, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read imported boot log sequence: %w", err)
		}
		seen[sequence] = true
	}
}

func (journal *NativeJournal) Sync() error {
	_, err := journal.command("--sync")
	return err
}

func (journal *NativeJournal) command(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(journal.ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) != 0 {
			return nil, fmt.Errorf("journalctl: %s: %w", strings.TrimSpace(string(exit.Stderr)), err)
		}
		return nil, fmt.Errorf("journalctl: %w", err)
	}
	return out, nil
}

func (journal *NativeJournal) Send(record Record, source string) error {
	if journal.conn == nil {
		addr := &net.UnixAddr{Name: "/run/systemd/journal/socket", Net: "unixgram"}
		connection, err := net.DialUnix("unixgram", nil, addr)
		if err != nil {
			return fmt.Errorf("connect to journald: %w", err)
		}
		journal.conn = connection
	}
	if err := journal.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := journal.conn.Write(journalEntry(record, source)); err != nil {
		return fmt.Errorf("send boot log to journald: %w", err)
	}
	return nil
}

func journalEntry(record Record, source string) []byte {
	priority := "6"
	switch record.Type {
	case "error":
		priority = "3"
	case "diagnostic":
		priority = "4"
	}
	data := fmt.Appendf(nil, "SYSLOG_IDENTIFIER=%s\nPRIORITY=%s\nNABOS_SOURCE=%s\nNABOS_STAGE=%s\nNABOS_EVENT=%s\n",
		journalIdentifier, priority, source, record.Stage, record.Type)
	if record.Attempt != 0 {
		data = fmt.Appendf(data, "NABOS_ATTEMPT=%d\n", record.Attempt)
	}
	if record.Slot != "" {
		data = fmt.Appendf(data, "NABOS_SLOT=%s\n", record.Slot)
	}
	if record.Sequence != 0 {
		data = fmt.Appendf(data, "NABOS_SEQ=%d\nNABOS_ELAPSED_MS=%d\n", record.Sequence, record.ElapsedMS)
	}
	if record.Errno != 0 {
		data = fmt.Appendf(data, "ERRNO=%d\n", record.Errno)
	}
	if strings.ContainsAny(record.Message, "\n\x00") {
		data = append(data, "MESSAGE\n"...)
		data = binary.LittleEndian.AppendUint64(data, uint64(len(record.Message)))
	} else {
		data = append(data, "MESSAGE="...)
	}
	data = append(data, record.Message...)
	return append(data, '\n')
}
