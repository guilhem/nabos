package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceSettingsAreIsolatedAndSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "application.json")
	st, _ := Open(path)
	uid := "d0:02:18:00:00:00:00:01"
	_, err := st.Update(func(s *Settings) error { s.Tags[uid] = TagAction{"webhook", "http://192.168.1.2/run"}; return nil })
	if err != nil {
		t.Fatal(err)
	}
	copy := st.Get()
	delete(copy.Tags, uid)
	if len(st.Get().Tags) != 1 {
		t.Fatal("Get leaked mutable map")
	}
	failed, err := st.Update(func(s *Settings) error { delete(s.Tags, uid); return errors.New("abort") })
	delete(failed.Tags, uid)
	if err == nil || len(st.Get().Tags) != 1 {
		t.Fatal("failed update changed state")
	}
	if _, err = st.Update(func(s *Settings) error { s.Tags[uid] = TagAction{"radio", "file:///etc/passwd"}; return nil }); err == nil {
		t.Fatal("unsafe URL accepted")
	}
	re, err := Open(path)
	if err != nil || len(re.Get().Tags) != 1 || !re.Get().Services.Books {
		t.Fatal("restart", err)
	}
}

func TestCorruptFileIsMovedAsideAndDefaultsUsed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.json")
	for name, content := range map[string]string{
		"truncated": `{"version":1,"ears":`,
		"invalid":   `{"version":1,"ears":[900,0]}`,
		"garbage":   "\x00\x00\xff",
	} {
		os.WriteFile(path, []byte(content), 0o600)
		st, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st.Recovered == "" || st.Get().Ears != Defaults().Ears {
			t.Fatalf("%s: not recovered: %+v", name, st.Get())
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: corrupt file left in place", name)
		}
		os.Remove(st.Recovered)
	}
}

func TestUpdateIsAtomicAndValidated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "application.json")
	st, _ := Open(path)
	if _, err := st.Update(func(s *Settings) error { s.Ears = [2]int{4, 2}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(func(s *Settings) error { s.Ears = [2]int{90, 0}; return nil }); err == nil {
		t.Fatal("invalid ears accepted")
	}
	if st.Get().Ears != ([2]int{4, 2}) {
		t.Fatal("rejected update leaked into memory")
	}
	re, err := Open(path)
	if err != nil || re.Get().Ears != ([2]int{4, 2}) || re.Recovered != "" {
		t.Fatalf("reload: %v %+v", err, re.Get())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatal("temporary file left behind")
		}
	}
}

func TestApplicationAdditiveFieldsSurviveOlderWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "application.json")
	raw := `{"version":1,"clock":{"days":[{"extra":42}]},"weather":{"future_id":9007199254740993},"ears":[7,9],"future_option":{"enabled":true,"nested":{"value":"keep"}},"future_map":{"removed":"old"},"future_array":["first"],"tags":{"d0:02:18:00:00:00:00:01":{"app":"ifttt","value":"event"}}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Recovered != "" || st.Get().Ears != [2]int{7, 9} {
		t.Fatalf("open additive settings: %v %+v", err, st.Get())
	}
	if _, err := st.Update(func(s *Settings) error { s.Ears = [2]int{4, 5}; delete(s.Tags, "d0:02:18:00:00:00:00:01"); return nil }); err != nil {
		t.Fatal(err)
	}
	// Simulate a newer slot editing a nested additive object and array, then
	// an older slot changing an unrelated setting.
	if _, err := Open(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	document["future_option"] = json.RawMessage(`{"enabled":true,"nested":{"value":"keep","added":true}}`)
	document["future_array"] = json.RawMessage(`["first","second"]`)
	data, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	older, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := older.Update(func(s *Settings) error { s.Ears = [2]int{6, 8}; return nil }); err != nil {
		t.Fatal(err)
	}
	re, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if re.Recovered != "" || re.Get().Ears != [2]int{6, 8} || len(re.Get().Tags) != 0 {
		t.Fatalf("reload older update: %v %+v", err, re.Get())
	}
	var got map[string]any
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["future_option"]; !ok {
		t.Fatal("additive field was discarded")
	}
	if got["future_map"] == nil {
		t.Fatal("additive map was discarded")
	}

	// A second compatible slot edits a nested additive object and array. The
	// first slot must retain both edits without replacing the containing objects.
	var future struct {
		Clock struct {
			Days []struct {
				Extra int `json:"extra"`
			} `json:"days"`
		} `json:"clock"`
		Weather struct {
			ID int64 `json:"future_id"`
		} `json:"weather"`
		Option struct {
			Nested struct {
				Value string `json:"value"`
				Added bool   `json:"added"`
			} `json:"nested"`
		} `json:"future_option"`
		Array []string `json:"future_array"`
	}
	if err := json.Unmarshal(data, &future); err != nil {
		t.Fatal(err)
	}
	if len(future.Clock.Days) == 0 || future.Clock.Days[0].Extra != 42 || future.Weather.ID != 9007199254740993 {
		t.Fatalf("lost nested additions: %+v", future)
	}
	if future.Option.Nested.Value != "keep" || !future.Option.Nested.Added || strings.Join(future.Array, ",") != "first,second" {
		t.Fatalf("nested additions or array edit lost: %+v", future)
	}
}

func TestApplicationSchemaRejectsSystemAndTrailingData(t *testing.T) {
	for _, raw := range []string{`null`, `{"version":1,"locale":"fr_FR"}`, `{"version":1,"auto_check_updates":false}`, `{"version":1} {"volume":33}`} {
		path := filepath.Join(t.TempDir(), "application.json")
		os.WriteFile(path, []byte(raw), 0600)
		st, err := Open(path)
		if err != nil || st.Recovered == "" {
			t.Fatalf("system or unsupported schema accepted: %s %v", raw, err)
		}
	}
}

func TestInitialSetupSurvivesOnlyUntilProvisioned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "application.json")
	check := func(want bool) *Store {
		t.Helper()
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.InitialSetup() != want {
			t.Fatalf("initial setup = %v, want %v", st.InitialSetup(), want)
		}
		return st
	}
	check(true)
	st := check(true)
	if _, err := st.Update(func(s *Settings) error { s.Ears[0] = 4; return nil }); err != nil {
		t.Fatal(err)
	}
	st = check(true)
	if _, err := st.Update(func(s *Settings) error {
		s.Admin.Hash = "first-admin"
		s.Ears[0] = 90
		return nil
	}); err == nil || !st.InitialSetup() {
		t.Fatal("invalid update sealed the initial setup")
	}
	if _, err := st.Update(func(s *Settings) error { s.Admin.Hash = "first-admin"; return nil }); err != nil || st.InitialSetup() {
		t.Fatal("admin commit did not seal initial setup", err)
	}
	opened := check(false)
	reset := opened.Get()
	reset.Admin = Admin{}
	if err := writeAtomic(path, reset); err != nil {
		t.Fatal(err)
	}
	if check(false).Get().Admin != (Admin{}) {
		t.Fatal("old-slot reset left administrator configured")
	}
}

func TestInitialSetupFailsClosedWithAmbiguousConfiguration(t *testing.T) {
	for _, mode := range []string{"old", "old_reset", "quarantine", "sidecar_unreadable"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "application.json")
			switch mode {
			case "old":
				if err := writeAtomic(path, Defaults()); err != nil {
					t.Fatal(err)
				}
			case "old_reset":
				settings := Defaults()
				settings.Admin.Hash = "old-admin"
				if err := writeAtomic(path, settings); err != nil {
					t.Fatal(err)
				}
				st, err := Open(path)
				if err != nil || st.InitialSetup() {
					t.Fatal("existing configured installation opened diagnostics", err)
				}
				if err := writeAtomic(path, Defaults()); err != nil {
					t.Fatal(err)
				}
			case "quarantine":
				if _, err := Open(path); err != nil {
					t.Fatal(err)
				}
				if err := WriteFile(path, []byte("{")); err != nil {
					t.Fatal(err)
				}
			case "sidecar_unreadable":
				if err := os.Mkdir(path+".setup", 0700); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				st, err := Open(path)
				if err != nil || st.InitialSetup() {
					t.Fatal("ambiguous installation opened diagnostics", err)
				}
			}
			st, _ := Open(path)
			if _, err := st.Update(func(s *Settings) error { s.Admin.Hash = "recovered-admin"; return nil }); err != nil {
				t.Fatal("diagnostic access state prevented ordinary setup", err)
			}
		})
	}
}

func TestUncertainWritePreservesVisibleAdministrator(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("renamed=%v", renamed), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "application.json")
			st, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Update(func(*Settings) error { return nil }); err != nil {
				t.Fatal(err)
			}
			next := st.Get()
			next.Admin.Hash = "persisted-admin-proof"
			uncertain := errors.New("directory fsync failed after rename")
			st.mu.Lock()
			_, err = st.commit(next, func(path string, settings []byte) error {
				if renamed {
					if err := WriteFile(path, settings); err != nil {
						return err
					}
				}
				return uncertain
			})
			st.mu.Unlock()
			if !errors.Is(err, uncertain) {
				t.Fatal("lost uncertain write error", err)
			}
			if st.InitialSetup() {
				t.Fatal("uncertain commit kept the journal public")
			}
			if _, err := st.Update(func(s *Settings) error { s.Ears = [2]int{1, 2}; return nil }); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if reopened.Recovered != "" {
				t.Fatalf("later update recovered settings unexpectedly: %s", reopened.Recovered)
			}
			want := Admin{}
			if renamed {
				want = next.Admin
			}
			if got := reopened.Get().Admin; got != want {
				t.Fatalf("later save overwrote administrator: %#v", got)
			}
			if reopened.InitialSetup() {
				t.Fatal("uncertain commit reopened the journal after restart")
			}
		})
	}
}
func writeAtomic(path string, s Settings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, append(raw, '\n'))
}

func TestUnsupportedVersionRemainsInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "application.json")
	raw := `{"version":2,"admin":{"hash":"new-format"}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if st, err := Open(path); err == nil || st != nil {
		t.Fatal("unsupported document opened for writes")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != raw {
		t.Fatal("unsupported document replaced", err)
	}
}
