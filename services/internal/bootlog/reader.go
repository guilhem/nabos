// Package bootlog reads the bootloader's diagnostic ring without changing the disk.
package bootlog

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strings"
)

var ErrUninitialized = errors.New("boot log is uninitialized")

type Record struct {
	Sequence  uint64 `json:"sequence"`
	Attempt   uint64 `json:"attempt"`
	ElapsedMS uint32 `json:"elapsed_ms"`
	Errno     uint32 `json:"errno,omitempty"`
	Type      string `json:"type"`
	Slot      string `json:"slot,omitempty"`
	Stage     string `json:"stage"`
	Message   string `json:"message"`
}

type Diagnostic struct {
	Type    string `json:"type"`
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

type Snapshot struct {
	Records []Record
	Corrupt int
}

func ReadDisk(path string) (Snapshot, error) {
	disk, err := os.Open(path)
	if err != nil {
		return Snapshot{}, err
	}
	defer disk.Close()
	return read(disk)
}

func read(disk io.ReaderAt) (Snapshot, error) {
	data := make([]byte, Size)
	if n, err := disk.ReadAt(data, Offset); err != nil {
		if errors.Is(err, io.EOF) {
			return Snapshot{}, fmt.Errorf("truncated boot log area: got %d of %d bytes", n, Size)
		}
		return Snapshot{}, fmt.Errorf("read boot log area: %w", err)
	}
	var blank [SectorSize]byte
	header := data[:SectorSize]
	if bytes.Equal(header, blank[:]) {
		return Snapshot{}, ErrUninitialized
	}
	if !bytes.HasPrefix(header, []byte(Magic)) || !bytes.Equal(header[len(Magic):], blank[len(Magic):]) {
		return Snapshot{}, errors.New("unrecognized boot log signature")
	}
	count := Size/SectorSize - 1
	var snap Snapshot
	for i := 1; i <= count; i++ {
		sector := data[i*SectorSize : (i+1)*SectorSize]
		if bytes.Equal(sector, blank[:]) {
			continue
		}
		record, ok := decode(sector)
		if !ok || (record.Sequence-1)%uint64(count)+1 != uint64(i) {
			snap.Corrupt++
			continue
		}
		snap.Records = append(snap.Records, record)
	}
	slices.SortFunc(snap.Records, func(a, b Record) int {
		return cmp.Compare(a.Sequence, b.Sequence)
	})
	return snap, nil
}

func decode(sector []byte) (Record, bool) {
	if string(sector[:4]) != "NBL1" || binary.LittleEndian.Uint32(sector[4:8]) != crc32.ChecksumIEEE(sector[8:]) {
		return Record{}, false
	}
	sequence := binary.LittleEndian.Uint64(sector[8:16])
	attempt := binary.LittleEndian.Uint64(sector[16:24])
	length := int(binary.LittleEndian.Uint16(sector[32:34]))
	stage, _, ended := bytes.Cut(sector[36:68], []byte{0})
	if attempt == 0 || attempt > sequence || length > len(sector)-68 ||
		!ended || len(stage) == 0 || bytes.IndexFunc(stage, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
		return Record{}, false
	}
	kinds := [...]string{"", "step", "message", "error"}
	kind := sector[34]
	slot := sector[35]
	if kind == 0 || int(kind) >= len(kinds) || (slot != 0 && slot != 'A' && slot != 'B') {
		return Record{}, false
	}
	record := Record{
		Sequence:  sequence,
		Attempt:   attempt,
		ElapsedMS: binary.LittleEndian.Uint32(sector[24:28]),
		Errno:     binary.LittleEndian.Uint32(sector[28:32]),
		Type:      kinds[kind],
		Stage:     string(stage),
		Message:   strings.ToValidUTF8(string(sector[68:68+length]), "�"),
	}
	if slot != 0 {
		record.Slot = string(rune(slot))
	}
	return record, true
}

func (snap Snapshot) diagnostics(after uint64) []Diagnostic {
	var diagnostics []Diagnostic
	if snap.Corrupt != 0 {
		diagnostics = append(diagnostics, Diagnostic{"diagnostic", "corrupt",
			fmt.Sprintf("Ignored %d invalid boot log sectors", snap.Corrupt)})
	}
	previous := after
	for _, record := range snap.Records {
		if record.Sequence <= after {
			continue
		}
		if record.Sequence-previous > 1 {
			diagnostics = append(diagnostics, Diagnostic{"diagnostic", "gap",
				fmt.Sprintf("Boot log sequences %d–%d are missing or no longer retained", previous+1, record.Sequence-1)})
		}
		previous = record.Sequence
	}
	return diagnostics
}

func (snap Snapshot) Dump(out io.Writer) error {
	encoder := json.NewEncoder(out)
	for _, record := range snap.Records {
		if err := encoder.Encode(record); err != nil {
			return err
		}
	}
	for _, diagnostic := range snap.diagnostics(0) {
		if err := encoder.Encode(diagnostic); err != nil {
			return err
		}
	}
	return nil
}
