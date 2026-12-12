// Package config stores application settings in application.json,
// written atomically (temp file, fsync, rename, fsync directory).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/guilhem/nabos/services/internal/mastodon"
	"github.com/guilhem/nabos/services/internal/triggers"
)

const Version = 1

type HM struct {
	Hour int `json:"hour"`
	Min  int `json:"min"`
}

type Day struct {
	Wakeup HM `json:"wakeup"`
	Sleep  HM `json:"sleep"`
}

type Clock struct {
	Chime       bool   `json:"chime"`
	SleepSounds bool   `json:"sleep_sounds"`
	PerDay      bool   `json:"per_day"`
	Wakeup      HM     `json:"wakeup"`
	Sleep       HM     `json:"sleep"`
	Days        [7]Day `json:"days"` // Monday first
	// Override forces sleep (true) or awake (false) until the schedule agrees or the app restarts.
	Override *bool `json:"override"`
}

type Weather struct {
	Location  string  `json:"location"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Unit      string  `json:"unit"`      // celsius | fahrenheit
	Animation string  `json:"animation"` // weather_and_rain | weather_only | rain_only | nothing
	Frequency int     `json:"frequency"` // 0 never, 1 ~hourly, 2 ~every 2-3 h, 3 wakeup and bedtime
}

type HomeAssistant struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Prefix   string `json:"discovery_prefix"`
}

type Admin struct {
	Salt       string `json:"salt"`
	Hash       string `json:"hash"`
	Iterations int    `json:"iterations"`
}

type AirQuality struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	Index   string `json:"index"`
	Visual  string `json:"visual"`
}

// TagAction stores the parameters which PyNab keeps locally, rather than on a tag.
type TagAction struct {
	App   string `json:"app"`
	Value string `json:"value"`
}

type Services struct {
	TaichiFrequency   int        `json:"taichi_frequency"`
	SurpriseFrequency int        `json:"surprise_frequency"`
	NextTaichi        time.Time  `json:"next_taichi"`
	NextSurprise      time.Time  `json:"next_surprise"`
	Eightball         bool       `json:"eightball"`
	Books             bool       `json:"books"`
	Radio             bool       `json:"radio"`
	Webhooks          bool       `json:"webhooks"`
	IFTTT             bool       `json:"ifttt"`
	IFTTTKey          string     `json:"ifttt_key"`
	AirQuality        AirQuality `json:"air_quality"`
}

type Settings struct {
	Version       int                  `json:"version"`
	Ears          [2]int               `json:"ears"`
	Admin         Admin                `json:"admin"`
	Clock         Clock                `json:"clock"`
	Weather       Weather              `json:"weather"`
	HomeAssistant HomeAssistant        `json:"home_assistant"`
	Services      Services             `json:"services"`
	Tags          map[string]TagAction `json:"tags"`
	Mastodon      mastodon.State       `json:"mastodon"`
}

func Defaults() Settings {
	s := Settings{
		Version: Version,
		Clock:   Clock{Chime: true, SleepSounds: true, Wakeup: HM{7, 0}, Sleep: HM{22, 0}},
		Weather: Weather{Unit: "celsius", Animation: "weather_and_rain", Frequency: 0},
		Services: Services{TaichiFrequency: 30, SurpriseFrequency: 30, Eightball: true, Books: true, Radio: true, Webhooks: true, IFTTT: true,
			AirQuality: AirQuality{Index: "aqi", Visual: "always"}},
		Tags: map[string]TagAction{},
	}
	s.HomeAssistant.Port = 1883
	s.HomeAssistant.Prefix = "homeassistant"
	for i := range s.Clock.Days {
		s.Clock.Days[i] = Day{Wakeup: HM{7, 0}, Sleep: HM{22, 0}}
	}
	return s
}

var (
	hostRe  = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)
	uidRe   = regexp.MustCompile(`^(?:[0-9a-f]{2}:){3,9}[0-9a-f]{2}$`)
	eventRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

func (h HM) valid() bool { return h.Hour >= 0 && h.Hour < 24 && h.Min >= 0 && h.Min < 60 }

// Validate rejects values the rest of the program cannot handle.
func (s *Settings) Validate() error {
	if s.Version != Version {
		return errors.New("unsupported application settings version")
	}
	if err := s.validateServices(); err != nil {
		return err
	}
	switch {
	case s.Ears[0] < 0 || s.Ears[0] > 16 || s.Ears[1] < 0 || s.Ears[1] > 16:
		return errors.New("ears must be 0-16")
	case !s.Clock.Wakeup.valid() || !s.Clock.Sleep.valid():
		return errors.New("invalid clock time")
	case s.Weather.Unit != "celsius" && s.Weather.Unit != "fahrenheit":
		return errors.New("invalid weather unit")
	case s.Weather.Frequency < 0 || s.Weather.Frequency > 3:
		return errors.New("invalid weather frequency")
	case s.Weather.Latitude < -90 || s.Weather.Latitude > 90 || s.Weather.Longitude < -180 || s.Weather.Longitude > 180:
		return errors.New("invalid coordinates")
	case s.HomeAssistant.Enabled && (!hostRe.MatchString(s.HomeAssistant.Host) || s.HomeAssistant.Port < 1 || s.HomeAssistant.Port > 65535):
		return errors.New("invalid Home Assistant broker")
	case s.HomeAssistant.Prefix == "" || len(s.HomeAssistant.Prefix) > 64:
		return errors.New("invalid discovery prefix")
	}
	switch s.Weather.Animation {
	case "weather_and_rain", "weather_only", "rain_only", "nothing":
	default:
		return errors.New("invalid weather animation")
	}
	for _, d := range s.Clock.Days {
		if !d.Wakeup.valid() || !d.Sleep.valid() {
			return errors.New("invalid clock time")
		}
	}
	return nil
}

func (s *Settings) validateServices() error {
	c := s.Services
	if c.TaichiFrequency < 0 || c.TaichiFrequency > 255 {
		return errors.New("invalid tai-chi frequency")
	}
	switch c.SurpriseFrequency {
	case 0, 30, 50, 125, 250:
	default:
		return errors.New("invalid surprise frequency")
	}
	if c.AirQuality.Index != "aqi" && c.AirQuality.Index != "pm25" {
		return errors.New("invalid air quality index")
	}
	switch c.AirQuality.Visual {
	case "always", "alert", "nothing":
	default:
		return errors.New("invalid air quality animation")
	}
	if len(c.AirQuality.Token) > 512 || len(c.IFTTTKey) > 512 {
		return errors.New("service key too long")
	}
	if len(s.Tags) > 1024 {
		return errors.New("too many tag associations")
	}
	for uid, action := range s.Tags {
		if !uidRe.MatchString(uid) {
			return errors.New("invalid tag UID")
		}
		switch action.App {
		case "ifttt":
			if !eventRe.MatchString(action.Value) {
				return errors.New("invalid IFTTT event")
			}
		case "radio", "webhook":
			if _, err := triggers.ValidateURL(action.Value); err != nil {
				return errors.New("invalid tag URL")
			}
		default:
			return errors.New("invalid tag application")
		}
	}
	return nil
}

func clone(s Settings) Settings {
	s.Tags = maps.Clone(s.Tags)
	if s.Tags == nil {
		s.Tags = map[string]TagAction{}
	}
	if s.Clock.Override != nil {
		v := *s.Clock.Override
		s.Clock.Override = &v
	}
	if s.Mastodon.LeftEar != nil {
		v := *s.Mastodon.LeftEar
		s.Mastodon.LeftEar = &v
	}
	if s.Mastodon.RightEar != nil {
		v := *s.Mastodon.RightEar
		s.Mastodon.RightEar = &v
	}
	return s
}

// Store guards the settings file. Readers get copies.
type Store struct {
	path         string
	mu           sync.Mutex
	cur          Settings
	document     map[string]any // present only for compatible extensions from a newer slot
	initialSetup bool
	// Recovered is set when a corrupt file was moved aside at load.
	Recovered string
}

// Open loads path. A missing file gives defaults; an unreadable or invalid
// file is renamed to <path>.corrupt-<unix> and defaults are used, so a damaged
// SD card sector never prevents the rabbit from starting.
// An unsupported version is left in place and cannot be opened for writes.
func Open(path string) (*Store, error) {
	st := &Store{path: path, cur: Defaults()}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		st.loadInitialSetup(true)
		return st, nil
	}
	if err == nil {
		s := Defaults()
		var header struct {
			Version *int `json:"version"`
		}
		if err = json.Unmarshal(raw, &header); err == nil && header.Version == nil {
			err = errors.New("missing application settings version")
		} else if err == nil && *header.Version != Version {
			return nil, fmt.Errorf("unsupported application settings version %d", *header.Version)
		}
		if err == nil {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&s); err != nil {
				// A compatible newer slot may have added fields. Still decode and
				// validate every known field; keep additions outside the typed settings.
				s = Defaults()
				if err = json.Unmarshal(raw, &s); err == nil {
					st.document, err = decodeDocument(raw)
					for key := range st.document {
						switch strings.ToLower(key) {
						case "locale", "timezone", "volume", "auto_check_updates", "auto_check", "updates", "voice_enabled":
							err = fmt.Errorf("legacy system setting %q", key)
						}
					}
				}
			}
		}
		if err == nil {
			err = s.Validate()
		}
		if err == nil {
			st.cur = s
			st.loadInitialSetup(false)
			return st, nil
		}
	}
	aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	if rerr := os.Rename(path, aside); rerr != nil {
		return nil, fmt.Errorf("settings unreadable (%v) and cannot be moved aside: %w", err, rerr)
	}
	st.Recovered = aside
	st.document = nil
	st.loadInitialSetup(false)
	return st, nil
}

// Keep proof of a fresh installation outside the settings decoded by older slots.
func (st *Store) loadInitialSetup(missing bool) {
	marker, err := os.ReadFile(st.path + ".setup")
	st.initialSetup = err == nil && string(marker) == "fresh\n"
	if st.Recovered != "" || st.cur.Admin.Hash != "" {
		_ = st.sealInitialSetup()
		return
	}
	if !st.initialSetup && !(missing && errors.Is(err, fs.ErrNotExist)) {
		return
	}
	dir := filepath.Dir(st.path)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		st.initialSetup = false
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(st.path)+".corrupt-") {
			_ = st.sealInitialSetup()
			st.initialSetup = false
			return
		}
	}
	if !st.initialSetup {
		st.initialSetup = WriteFile(st.path+".setup", []byte("fresh\n")) == nil
	}
}

func (st *Store) sealInitialSetup() error {
	if !st.initialSetup {
		return nil
	}
	if err := WriteFile(st.path+".setup", []byte("provisioned\n")); err != nil {
		return err
	}
	st.initialSetup = false
	return nil
}

// InitialSetup permits unauthenticated diagnostics on a verified fresh installation.
func (st *Store) InitialSetup() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.initialSetup && st.Recovered == "" && st.cur.Admin.Hash == ""
}

func (st *Store) Get() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return clone(st.cur)
}

// Update applies fn to a copy, validates and persists it before publishing it.
func (st *Store) Update(fn func(*Settings) error) (Settings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := clone(st.cur)
	if err := fn(&next); err != nil {
		return clone(st.cur), err
	}
	next.Version = Version
	if err := next.Validate(); err != nil {
		return clone(st.cur), err
	}
	return st.commit(next, WriteFile)
}

// Called with mu held. An uncertain reply must not erase a visible commit later.
func (st *Store) commit(next Settings, write func(string, []byte) error) (Settings, error) {
	if next.Admin.Hash != "" || st.cur.Admin.Hash != "" {
		// Seal before the settings write. An uncertain reply may mean the new
		// password was persisted, and an older slot can later erase the hash.
		if err := st.sealInitialSetup(); err != nil {
			return clone(st.cur), err
		}
	}
	expected, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return clone(st.cur), err
	}
	var merged map[string]any
	if st.document != nil {
		merged, err = decodeDocument(expected)
		if err != nil {
			return clone(st.cur), err
		}
		preserveAdditions(merged, st.document, false)
		expected, err = json.MarshalIndent(merged, "", "  ")
		if err != nil {
			return clone(st.cur), err
		}
	}
	expected = append(expected, '\n')
	err = write(st.path, expected)
	visible := err == nil
	if !visible {
		raw, readErr := os.ReadFile(st.path)
		visible = readErr == nil && bytes.Equal(raw, expected)
	}
	if visible {
		st.cur = clone(next)
		st.document = merged
	}
	return clone(st.cur), err
}

func decodeDocument(raw []byte) (map[string]any, error) {
	var doc map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber() // unknown integer identifiers may exceed float64 precision
	err := d.Decode(&doc)
	return doc, err
}

// Settings objects have fixed fields, except tags, whose keys are user data.
// A deleted tag must stay deleted. Fixed arrays (clock.days) match by index.
func preserveAdditions(current, previous any, tags bool) {
	switch dst := current.(type) {
	case map[string]any:
		src, _ := previous.(map[string]any)
		for k, v := range src {
			key := k
			if _, ok := dst[key]; !ok {
				if tags {
					continue
				}
				// encoding/json accepts case-insensitive struct field names.
				// Never reinsert a stale alias of a known field (notably Admin).
				for name := range dst {
					if strings.EqualFold(name, k) {
						key = name
						break
					}
				}
				if _, known := dst[key]; !known {
					dst[key] = v
					continue
				}
			}
			preserveAdditions(dst[key], v, key == "tags" && !tags)
		}
	case []any:
		src, _ := previous.([]any)
		for i := range min(len(src), len(dst)) {
			preserveAdditions(dst[i], src[i], false)
		}
	}
}

// WriteFile replaces a private configuration file atomically and durably.
func WriteFile(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
