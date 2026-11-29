package bootlog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ringImage() []byte {
	image := make([]byte, Offset+Size)
	copy(image[Offset:], Magic)
	return image
}

func putRecord(image []byte, seq, attempt uint64, kind byte, slot byte, stage, message string) []byte {
	index := (seq-1)%uint64(Size/SectorSize-1) + 1
	offset := Offset + int(index)*SectorSize
	data := image[offset : offset+SectorSize]
	copy(data, "NBL1")
	binary.LittleEndian.PutUint64(data[8:16], seq)
	binary.LittleEndian.PutUint64(data[16:24], attempt)
	binary.LittleEndian.PutUint32(data[24:28], 123)
	binary.LittleEndian.PutUint16(data[32:34], uint16(len(message)))
	data[34], data[35] = kind, slot
	copy(data[36:68], stage)
	copy(data[68:], message)
	binary.LittleEndian.PutUint32(data[4:8], crc32.ChecksumIEEE(data[8:]))
	return data
}

func TestDumpRetainsFailedAndRecoveredAttempts(t *testing.T) {
	image := ringImage()
	putRecord(image, 1, 1, 1, 0, "autoboot", "")
	putRecord(image, 2, 1, 3, 'B', "slot-script-load", "Could not read slot script")
	putRecord(image, 3, 3, 1, 0, "autoboot", "")
	putRecord(image, 4, 3, 1, 'B', "kernel-handoff", "Booting Linux")
	snap, err := read(bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := snap.Dump(&out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.Contains(lines[1], `"sequence":2,"attempt":1,"elapsed_ms":123,"type":"error","slot":"B"`) ||
		!strings.Contains(lines[3], `"sequence":4,"attempt":3,"elapsed_ms":123,"type":"step","slot":"B"`) {
		t.Fatal(out.String())
	}
}

func TestReadWrapAndInvalidSector(t *testing.T) {
	image := ringImage()
	last := uint64(Size/SectorSize - 1)
	putRecord(image, last, last, 1, 'A', "autoboot", "")
	putRecord(image, last+1, last, 2, 'A', "truncated", "Console limit reached")
	bad := putRecord(image, last+2, last, 1, 'A', "kernel-handoff", "")
	bad[100] ^= 1
	putRecord(image, last+3, last+3, 1, 'B', "autoboot", "")
	// Valid CRC, but a sequence that could not have been written here.
	copy(image[Offset+4*SectorSize:], image[Offset+3*SectorSize:Offset+4*SectorSize])
	snap, err := read(bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, record := range snap.Records {
		got = append(got, record.Sequence)
	}
	if !reflect.DeepEqual(got, []uint64{last, last + 1, last + 3}) || snap.Corrupt != 2 {
		t.Fatalf("records %v, corrupt %d", got, snap.Corrupt)
	}
	diagnostics := snap.diagnostics(last - 1)
	if len(diagnostics) != 2 || diagnostics[0].Stage != "corrupt" || diagnostics[1].Stage != "gap" {
		t.Fatalf("diagnostics: %+v", diagnostics)
	}
}

func TestReadRejectsInvalidSignatureAndShortImage(t *testing.T) {
	image := ringImage()
	if _, err := read(bytes.NewReader(image[:len(image)-1])); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("truncated image error = %v", err)
	}
	image[Offset+len(Magic)] = 1
	if _, err := read(bytes.NewReader(image)); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("invalid signature error = %v", err)
	}
	clear(image)
	if _, err := read(bytes.NewReader(image)); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("blank image error = %v", err)
	}
}

type memoryJournal struct {
	seen    map[uint64]bool
	records []Record
	sources []string
	syncErr error
	drop    uint64
}

func (j *memoryJournal) Seen([]Record) (map[uint64]bool, error) { return j.seen, nil }
func (j *memoryJournal) Sync() error                            { return j.syncErr }
func (j *memoryJournal) Send(record Record, source string) error {
	j.records = append(j.records, record)
	j.sources = append(j.sources, source)
	if record.Sequence != 0 && record.Sequence != j.drop {
		j.seen[record.Sequence] = true
	}
	return nil
}

func TestImportDoesNotAdvanceIfJournaldDropsAnEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursor")
	snapshot := Snapshot{Records: []Record{{Sequence: 1, Attempt: 1, Type: "step", Stage: "autoboot"}}}
	journal := &memoryJournal{seen: make(map[uint64]bool), drop: 1}
	if err := snapshot.Import(path, journal); err == nil || !strings.Contains(err.Error(), "did not retain") {
		t.Fatalf("expected dropped entry error, got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor changed after dropped entry: %v", err)
	}
}

func TestImportDoesNotAdvanceBeforeSyncAndDeduplicatesReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursor")
	snapshot := Snapshot{Records: []Record{
		{Sequence: 1, Attempt: 1, Type: "step", Stage: "autoboot"},
		{Sequence: 2, Attempt: 1, Type: "error", Stage: "slot-script-load"},
	}}
	journal := &memoryJournal{seen: make(map[uint64]bool), syncErr: errors.New("sync failed")}
	if err := snapshot.Import(path, journal); !errors.Is(err, journal.syncErr) {
		t.Fatalf("expected sync failure, got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor changed after sync failure: %v", err)
	}
	// Only the first datagram reached the journal. Retry must replay the second.
	delete(journal.seen, 2)
	journal.syncErr = nil
	if err := snapshot.Import(path, journal); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "2\n" || len(journal.records) != 3 || journal.records[2].Sequence != 2 {
		t.Fatalf("retry cursor=%q, err=%v, records=%+v", raw, err, journal.records)
	}
	if err := snapshot.Import(path, journal); err != nil || len(journal.records) != 3 {
		t.Fatalf("reimport err=%v, records=%+v", err, journal.records)
	}
}

func TestJournalFieldsKeepMessageFromInjectingFields(t *testing.T) {
	record := Record{
		Sequence: 8, Attempt: 7, Slot: "B", Type: "error", Stage: "load-initrd", Errno: 5,
		Message: "header\n_BOOT_ID=unexpected",
	}
	packet := journalEntry(record, "uboot")
	fields, message, ok := bytes.Cut(packet, []byte("MESSAGE\n"))
	if !ok || !bytes.Contains(fields, []byte("NABOS_ATTEMPT=7\n")) ||
		!bytes.Contains(fields, []byte("NABOS_SEQ=8\n")) || !bytes.Contains(fields, []byte("ERRNO=5\n")) ||
		bytes.Contains(fields, []byte("_BOOT_ID=")) || len(message) < 8 ||
		binary.LittleEndian.Uint64(message[:8]) != uint64(len(record.Message)) ||
		string(message[8:]) != record.Message+"\n" {
		t.Fatalf("invalid native journal datagram %q", packet)
	}
}

func TestLinuxMilestonesUseAttemptFromKernelCommandLine(t *testing.T) {
	journal := &memoryJournal{}
	if err := Linux("quiet rauc.slot=A", "", journal); err != nil {
		t.Fatal(err)
	}
	const cmdline = "ro rauc.slot=B nabos.boot_attempt=13 quiet"
	if err := Linux(cmdline, "", journal); err != nil {
		t.Fatal(err)
	}
	if err := Linux(cmdline, "unhealthy", journal); err != nil {
		t.Fatal(err)
	}
	if len(journal.records) != 2 || journal.records[0].Attempt != 13 || journal.records[0].Slot != "B" ||
		journal.records[0].Stage != "linux-reached" || journal.records[1].Stage != "linux-health" ||
		journal.records[1].Type != "error" || !reflect.DeepEqual(journal.sources, []string{"linux", "linux"}) {
		t.Fatalf("Linux milestones: %+v (%v)", journal.records, journal.sources)
	}
}
