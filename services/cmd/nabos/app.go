package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guilhem/nabos/services/internal/airquality"
	"github.com/guilhem/nabos/services/internal/chatgpt"
	"github.com/guilhem/nabos/services/internal/clock"
	"github.com/guilhem/nabos/services/internal/config"
	"github.com/guilhem/nabos/services/internal/device"
	"github.com/guilhem/nabos/services/internal/ha"
	"github.com/guilhem/nabos/services/internal/network"
	"github.com/guilhem/nabos/services/internal/rabbit"
	"github.com/guilhem/nabos/services/internal/soundpack"
	"github.com/guilhem/nabos/services/internal/triggers"
	"github.com/guilhem/nabos/services/internal/voice"
	"github.com/guilhem/nabos/services/internal/weather"
	"github.com/guilhem/nabos/services/internal/web"
)

const cmdTTL = time.Minute

type App struct {
	env             Env
	store           *config.Store
	rabbit          *rabbit.Engine
	auth            *web.Auth
	proxy           *web.ProxyPolicy
	prefs           *web.PreferencesPolicy
	wx              *weather.Client
	device          *device.Client
	net             *network.Client
	agent           *maintenanceAgent
	ha              *ha.Bridge
	started         time.Time
	ctx             context.Context
	events          chan appEvent
	mediaGate       mediaGate
	interaction     *interaction
	radioCancel     context.CancelFunc
	mediaCancel     context.CancelFunc
	serviceErrors   map[string]string
	aq              *airquality.Client
	triggers        *triggers.Client
	airKick         chan struct{}
	aqMu            sync.Mutex
	airResult       *airquality.Result
	airFetched      time.Time
	airQuery        airquality.Query
	mastodonMu      sync.Mutex
	wifiMu          sync.Mutex
	haMu            sync.Mutex
	updateUploadMu  sync.Mutex
	chatGPT         chatGPTAccount
	frenchVoice     *voice.Store
	voiceFetching   bool
	voiceError      string
	setupGeneration string
	diagnostics     setupDiagnostics
	wifi            *wifiSession
	mastodonKick    chan struct{}
	oauth           *oauthLogin
	soundpack       *soundpack.Manager
	catalogError    string

	voicePreviewDone    chan struct{}
	voicePreviewMessage string

	clockKick, weatherKick, haKick chan struct{}

	wxMu      sync.Mutex
	wxPlace   weather.Place
	wxRequest uint64
	forecast  *weather.Forecast
	wxErr     string

	mu            sync.Mutex
	clk           clock.State
	lastTag       *productTag
	network       string
	announcements weatherSchedule
	indicator     string
	haErr         string
}

func NewApp(env Env) (*App, error) {
	frenchVoice, err := newFrenchVoiceStore(env.DataDir)
	if err != nil {
		return nil, err
	}
	prefs := web.LoadPreferences(filepath.Join(env.DataDir, "preferences.json"))
	if _, err := prefs.Current(); err != nil {
		slog.Error("invalid preferences", "err", err)
	}
	proxy := web.LoadProxy(filepath.Join(env.DataDir, "trusted-proxies"))
	if _, err := proxy.Current(); err != nil {
		slog.Error("proxy configuration disabled", "err", err)
	}
	store, err := config.Open(filepath.Join(env.DataDir, "application.json"))
	if err != nil {
		return nil, err
	}
	if store.Recovered != "" {
		slog.Error("settings file was corrupt, defaults restored", "saved_as", store.Recovered)
	}
	pack, packReason := openSoundpack(env.DataDir)
	// A manual sleep/wakeup lasts only until restart; boot follows the schedule.
	if store.Get().Clock.Override != nil {
		if _, err := store.Update(func(s *config.Settings) error { s.Clock.Override = nil; return nil }); err != nil {
			return nil, fmt.Errorf("reset clock override: %w", err)
		}
	}
	identity, err := os.ReadFile("/etc/machine-id")
	if err != nil || len(strings.TrimSpace(string(identity))) != 32 {
		return nil, errors.New("device machine-id is missing or invalid")
	}
	// All images have the same hostname. Use the per-device persistent identity,
	// hashed for this application instead of exposing the system machine-id.
	node := fmt.Sprintf("nabos_%x", sha256.Sum256([]byte("nabos-ha:"+strings.TrimSpace(string(identity)))))
	a := &App{
		chatGPT:   chatgpt.New(env.DataDir),
		soundpack: pack, catalogError: packReason,
		frenchVoice:   frenchVoice,
		env:           env,
		store:         store,
		auth:          web.NewAuth(store, prefs),
		proxy:         proxy,
		prefs:         prefs,
		wx:            weather.NewClient(env.WeatherURL, env.GeocodingURL),
		started:       time.Now(),
		clockKick:     make(chan struct{}, 1),
		weatherKick:   make(chan struct{}, 1),
		haKick:        make(chan struct{}, 1),
		clk:           clock.State{LastChime: -1},
		network:       "ok",
		ctx:           context.Background(),
		events:        make(chan appEvent, 128),
		mediaGate:     make(mediaGate, 1),
		serviceErrors: map[string]string{},
		aq:            airquality.NewClient(),
		triggers:      triggers.NewClient(),
		airKick:       make(chan struct{}, 1),
		mastodonKick:  make(chan struct{}, 1),
	}
	client, err := device.Open()
	if err != nil {
		return nil, err
	}
	a.device, a.net = client, &network.Client{Client: client}
	a.agent = &maintenanceAgent{app: a}
	if err := a.device.Conn.Export(a.agent, device.Path("Agent"), device.Interface("Agent")); err != nil {
		client.Close()
		return nil, err
	}
	a.ha = &ha.Bridge{Node: node, Model: "Nabaztag", Version: env.Version, OnCommand: a.haCommand}
	a.rabbit = rabbit.New(rabbit.Options{SoundsDirs: env.SoundsDirs, ChorDirs: env.ChorDirs, Version: env.Version}, rabbit.Handlers{
		OnState:      a.onState,
		OnButtonDown: a.onButtonDown,
		OnEvent: func(e rabbit.Event) {
			select {
			case a.events <- appEvent{Event: e, received: time.Now()}:
			default:
				slog.Warn("event queue full", "event", e.Kind)
			}
		},
		OnOnline: func() { go a.resync() },
	})
	return a, nil
}

func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (a *App) Run(ctx context.Context) error {
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	a.diagnostics.record("nabos", "started")
	a.ctx = ctx
	if a.soundpack != nil {
		go a.soundpack.Run(ctx)
	}
	defer a.device.Close()
	a.agent.holdRecovery()
	go a.eventLoop(ctx)
	defer func() {
		cancelRun()
		a.stopMedia()
		a.mu.Lock()
		preview := a.voicePreviewDone
		a.mu.Unlock()
		if preview != nil {
			<-preview
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a.rabbit.Stop(stopCtx)
		a.ha.Stop()
	}()
	if err := a.rabbit.Start(ctx); err != nil {
		return err
	}
	a.startHA()
	go a.deviceLoop(ctx)
	srv := &http.Server{Addr: a.env.HTTPAddr, Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	defer func() {
		shutdown, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		_ = srv.Shutdown(shutdown)
	}()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	go a.clockLoop(ctx)
	go a.weatherLoop(ctx)
	go a.networkLoop(ctx)
	go a.servicesLoop(ctx)
	slog.Info("nabos started", "version", a.env.Version, "http", a.env.HTTPAddr)
	select {
	case <-ctx.Done():
	case <-a.device.Conn.Context().Done():
		return errors.New("system bus disconnected")
	case err := <-errc:
		return err
	}
	return nil
}

func (a *App) startHA() {
	a.haMu.Lock()
	defer a.haMu.Unlock()
	a.startHALocked()
}

func (a *App) startHALocked() {
	prefs, _ := a.prefs.Current()
	a.setHAErr(a.ha.Start(a.store.Get().HomeAssistant, prefs.Name))
}

func (a *App) send(command rabbit.Command) {
	if command.Action == rabbit.Play || command.Action == rabbit.Message {
		go func() { a.serviceError("media", a.media(a.ctx, command, 10*time.Minute)) }()
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 3*time.Second)
	defer cancel()
	command.Deadline = time.Now().Add(cmdTTL)
	if _, err := a.rabbit.Send(ctx, command); err != nil {
		slog.Warn("rabbit command not sent", "action", command.Action, "err", err)
	}
}

// do sends a command and waits for its result (UI actions).
func (a *App) do(ctx context.Context, command rabbit.Command, wait time.Duration) error {
	if command.Action == rabbit.Play || command.Action == rabbit.Message {
		return a.media(ctx, command, wait)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	command.Deadline = time.Now().Add(wait)
	r, err := a.rabbit.Do(ctx, command)
	if err != nil {
		return err
	}
	return r.Err()
}

func earsCommand(left, right int) rabbit.Command {
	l, r := uint8(left), uint8(right)
	return rabbit.Command{Action: rabbit.Ears, Left: &l, Right: &r}
}

func (a *App) systemSettings(ctx context.Context) (device.Settings, error) {
	owner, err := a.device.TrustedOwner(ctx)
	if err != nil {
		return device.Settings{}, err
	}
	_, settings, err := a.device.ForOwner(owner).ReadConfig(ctx)
	if err == nil {
		err = a.device.Authenticate(ctx, owner)
	}
	if err != nil {
		return device.Settings{}, err
	}
	return settings, nil
}
func (a *App) location() *time.Location {
	settings, err := a.systemSettings(a.ctx)
	if err == nil {
		if loc, err := time.LoadLocation(settings.Timezone); err == nil {
			return loc
		}
	}
	return time.UTC
}
func (a *App) clockSnapshot() (clock.Quality, string, time.Time) {
	source, now, err := a.device.Clock(a.ctx)
	if err != nil {
		return clock.Unknown, "unknown", time.Now()
	}
	switch source {
	case "ntp", "manual":
		return clock.Exact, source, now
	case "restored":
		return clock.Coarse, source, now
	default:
		return clock.Unknown, "unknown", now
	}
}
func (a *App) clockQuality() (clock.Quality, string) {
	q, source, _ := a.clockSnapshot()
	return q, source
}
func (a *App) SetClock(t time.Time) error {
	if err := a.device.SetTime(a.ctx, t); err != nil {
		return err
	}
	kick(a.clockKick)
	return nil
}

func (a *App) publishSettings(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	settings, err := a.systemSettings(ctx)
	if err == nil {
		a.applySettings(settings)
	}
}

func (a *App) applySettings(settings device.Settings) {
	a.mu.Lock()
	n := a.network
	a.mu.Unlock()
	a.rabbit.SetSettings(settings.Locale, n)
}

// resync restores product settings after hardware reconnects.
func (a *App) resync() {
	a.agent.mu.Lock()
	blocked := a.agent.recovering || a.agent.held
	a.agent.mu.Unlock()
	if blocked {
		return
	}
	a.stopMedia()
	a.restoreRabbit()
}

func (a *App) restoreRabbit() {
	st := a.store.Get()
	a.send(earsCommand(st.Ears[0], st.Ears[1]))
	a.mu.Lock()
	indicator := a.indicator
	a.mu.Unlock()
	a.send(rabbit.Command{Action: rabbit.Indicator, Animation: indicators[indicator]})
	a.pushInfos()
	kick(a.airKick)
	kick(a.clockKick)
}

func (a *App) onState(s rabbit.State) {
	a.diagnostics.observeButton(s.Hardware.Button, s.Hardware.Model != "")
	a.mu.Lock()
	if s.State != "playing" {
		asleep := s.State == "asleep"
		a.clk.Asleep = &asleep
	}
	a.mu.Unlock()
	// ponytail: coalesce state snapshots; queue transitions if every one is needed.
	kick(a.haKick)
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func (a *App) setOverride(sleep bool) {
	if _, err := a.store.Update(func(s *config.Settings) error { s.Clock.Override = &sleep; return nil }); err != nil {
		slog.Error("settings", "err", err)
	}
	kick(a.clockKick)
}

func (a *App) onButtonDown(edge uint64) {
	if outcome := a.auth.MarkPresence(edge); outcome != "" {
		a.diagnostics.record("button-press", outcome)
	}
}

func (a *App) onEvent(e appEvent) {
	if !a.rabbit.EventCurrent(e.Event) {
		return
	}
	if e.Kind == "button" {
		a.ha.Button(e.Button)
		if e.Button == "double_click_and_hold" {
			a.stopInteraction()
			a.serviceError("admin", a.auth.Reset())
			return
		}
	}
	if a.interactionEvent(e) {
		return
	}
	switch e.Kind {
	case "button":
		switch e.Button {
		case "click":
			if a.voiceCommandForClick() {
				return
			}
			a.setOverride(false)
		case "hold":
			a.device.VoiceCommand(a.ctx, "start_listening")
		case "triple_click":
			if err := a.device.PowerOff(a.ctx); err != nil {
				slog.Error("power off", "err", err)
			}
		case "click_and_hold":
			if a.store.Get().Services.Eightball {
				a.serviceError("eightball", a.startInteraction("eightball", ""))
			}
		}
	case "ears":
		a.store.Update(func(s *config.Settings) error {
			if e.Left != nil {
				s.Ears[0] = int(*e.Left)
			}
			if e.Right != nil {
				s.Ears[1] = int(*e.Right)
			}
			return nil
		})
		a.mastodonEars(e.Left, e.Right)
	case "rfid":
		if e.Tag == nil {
			return
		}
		tag := tagFromHardware(*e.Tag)
		if !e.received.IsZero() {
			tag.Received = e.received
		}
		a.mu.Lock()
		a.lastTag = &tag
		a.mu.Unlock()
		a.ha.Tag(tag.payload())
		if tag.Removed {
			return
		}
		switch tag.App {
		case "clock":
			a.setOverride(!(len(tag.Data) > 0 && tag.Data[0] == 1))
		case "weather":
			day := 0
			if len(tag.Data) > 0 && tag.Data[0] == 2 {
				day = 1
			}
			go a.announceWeather(day)
		default:
			go a.serviceTag(tag)
		}
	}
}

func (a *App) haCommand(c ha.Command) {
	switch c.Name {
	case "sleep":
		a.setOverride(c.Value == "ON")
	case "chime":
		if err := a.sayTime(); err != nil {
			slog.Warn("chime from Home Assistant", "err", err)
		}
	case "weather":
		a.announceWeather(0)
	case "weather_tomorrow":
		a.announceWeather(1)
	case "taichi", "surprise", "eightball", "airquality", "carrot", "birthday", "autopromo":
		go func() {
			name, kind := c.Name, ""
			if name == "carrot" || name == "birthday" || name == "autopromo" {
				name, kind = "surprise", name
			}
			a.serviceError(name, a.performService(a.ctx, name, "default", kind))
		}()
	case "volume":
		v, err := strconv.ParseUint(c.Value, 10, 32)
		if err != nil || v > 100 {
			return
		}
		revision, settings, err := a.device.ReadConfig(a.ctx)
		if err == nil {
			settings.Volume = uint32(v)
			_, err = a.device.UpdateConfig(a.ctx, revision, settings)
		}
		a.serviceError("volume", err)
	case "left_ear", "right_ear":
		var v int
		fmt.Sscan(c.Value, &v)
		st, err := a.store.Update(func(s *config.Settings) error {
			s.Ears[map[string]int{"left_ear": 0, "right_ear": 1}[c.Name]] = v
			return nil
		})
		if err == nil {
			a.send(earsCommand(st.Ears[0], st.Ears[1]))
		}
	}
}

// Weather

func weatherPlace(cfg config.Weather) weather.Place {
	return weather.Place{Label: cfg.Location, Latitude: cfg.Latitude, Longitude: cfg.Longitude}
}

// Reconcile on reads too: a request can arrive before the weather loop sees a settings change.
// The caller holds wxMu.
func (a *App) weatherConfigLocked() config.Weather {
	cfg := a.store.Get().Weather
	if place := weatherPlace(cfg); place != a.wxPlace {
		a.wxPlace = place
		a.wxRequest++
		a.forecast, a.wxErr = nil, ""
	}
	return cfg
}

func (a *App) currentWeather() (config.Weather, *weather.Forecast, string) {
	a.wxMu.Lock()
	defer a.wxMu.Unlock()
	cfg := a.weatherConfigLocked()
	return cfg, a.forecast, a.wxErr
}

func (a *App) refreshWeather(ctx context.Context) {
	a.wxMu.Lock()
	cfg := a.weatherConfigLocked()
	a.wxRequest++
	request := a.wxRequest
	a.wxMu.Unlock()
	if cfg.Location == "" {
		a.pushInfos()
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := a.wx.Fetch(ctx, cfg.Latitude, cfg.Longitude)
	a.wxMu.Lock()
	a.weatherConfigLocked()
	if request != a.wxRequest {
		a.wxMu.Unlock()
		return
	}
	if err != nil {
		a.wxErr = err.Error()
		// Keep a recent forecast when the Internet is briefly unavailable.
		if a.forecast != nil && time.Since(a.forecast.Fetched) > 6*time.Hour {
			a.forecast = nil
		}
	} else {
		a.forecast, a.wxErr = f, ""
	}
	a.wxMu.Unlock()
	if err != nil {
		slog.Warn("weather unavailable", "err", err)
	}
	a.pushInfos()
}

func (a *App) pushInfos() {
	cfg, f, _ := a.currentWeather()
	wi, ri := weather.Infos(cfg, f)
	a.send(rabbit.Command{Action: rabbit.Info, InfoID: "weather", Animation: wi})
	a.send(rabbit.Command{Action: rabbit.Info, InfoID: "weather_rain", Animation: ri})
}

func (a *App) weatherLoop(ctx context.Context) {
	for {
		a.refreshWeather(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Minute):
		case <-a.weatherKick:
		}
	}
}

func (a *App) announceWeather(day int) {
	cfg, f, _ := a.currentWeather()
	if f == nil || time.Since(f.Fetched) > time.Hour {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		a.refreshWeather(ctx)
		cancel()
		cfg, f, _ = a.currentWeather()
	}
	a.send(weather.Message(cfg, f, day))
}

// Network, updates

func (a *App) networkLoop(ctx context.Context) {
	for {
		n, err := a.device.Connectivity(ctx)
		if err != nil {
			n = "offline"
		}
		a.mu.Lock()
		changed := n != a.network
		a.network = n
		a.mu.Unlock()
		if changed {
			slog.Info("network", "status", n)
			a.publishSettings(ctx)
			if n == "ok" {
				kick(a.weatherKick)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// Home Assistant

func (a *App) setHAErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.haErr = err.Error()
	} else {
		a.haErr = ""
	}
}

// Voice lifecycle belongs to device-core; only product LED/button policy lives here.
func (a *App) voiceSupported() bool {
	supported, err := a.device.VoiceSupported(a.ctx)
	return err == nil && supported
}
func (a *App) voiceEnabled() bool {
	settings, err := a.systemSettings(a.ctx)
	return err == nil && settings.VoiceEnabled
}
func (a *App) SetVoice(on bool) error { return a.device.EnableVoice(a.ctx, on) }

var indicators = map[string]*rabbit.Animation{
	"listening": {Tempo: 50, Frames: [][3]rabbit.RGB{{{0, 0, 255}, {0, 0, 255}, {0, 0, 255}}}},
	"thinking":  {Tempo: 25, Frames: [][3]rabbit.RGB{{{128, 0, 255}, {}, {128, 0, 255}}, {{}, {128, 0, 255}, {}}}},
	"speaking":  {Tempo: 20, Frames: [][3]rabbit.RGB{{{}, {0, 255, 0}, {}}, {{0, 255, 0}, {0, 255, 0}, {0, 255, 0}}}},
	"error":     {Tempo: 15, Frames: [][3]rabbit.RGB{{{255, 0, 0}, {255, 0, 0}, {255, 0, 0}}, {}}},
	"timer":     {Tempo: 25, Frames: [][3]rabbit.RGB{{{255, 128, 0}, {}, {255, 128, 0}}, {{}, {255, 128, 0}, {}}}},
}

func (a *App) setIndicator(name string) {
	a.mu.Lock()
	same := a.indicator == name
	a.indicator = name
	a.mu.Unlock()
	if !same {
		a.send(rabbit.Command{Action: rabbit.Indicator, Animation: indicators[name]})
	}
}

func (a *App) voiceEvent(event string, data map[string]any) {
	if event == "status" {
		event = str(data, "status")
	}
	switch event {
	case "wake_word_detected", "listening":
		a.setIndicator("listening")
	case "thinking":
		a.setIndicator("thinking")
	case "tts_speaking":
		a.setIndicator("speaking")
	case "timer_ringing":
		a.setIndicator("timer")
	case "pipeline_error":
		a.setIndicator("error")
		time.AfterFunc(1500*time.Millisecond, func() { a.setIndicator("") })
	case "idle", "tts_finished", "disconnected", "snapshot", "disabled", "unsupported", "connecting", "muted", "media_player_playing":
		a.setIndicator("")
	}
}

// voiceCommandForClick sends the context command of LVA's action button and
// reports whether the click was consumed.
func (a *App) voiceCommandForClick() bool {
	state, err := a.device.VoiceState(a.ctx)
	if err != nil {
		return false
	}
	command := ""
	switch state {
	case "timer_ringing":
		command = "stop_timer_ringing"
	case "wake_word_detected", "listening", "thinking", "tts_speaking":
		command = "stop_pipeline"
	case "media_player_playing":
		command = "stop_media_player"
	}
	return command != "" && a.device.VoiceCommand(a.ctx, command) == nil
}

// A missing lock or volatile rescue disk must not prevent Wi-Fi and account setup.
func openSoundpack(dataDir string) (*soundpack.Manager, string) {
	_, err := os.Stat(filepath.Join(filepath.Dir(dataDir), ".volatile"))
	if !errors.Is(err, os.ErrNotExist) {
		return nil, "Stockage persistant indisponible : téléchargement désactivé."
	}
	lock := os.Getenv("NABOS_SOUNDPACK_LOCK")
	if lock == "" {
		lock = "/etc/nabos/soundpack.json"
	}
	pack, err := soundpack.New(lock, filepath.Join(dataDir, "soundpack"), filepath.Join(dataDir, "media", "managed-sounds"))
	if err != nil {
		slog.Warn("sound catalog unavailable", "err", err)
		return nil, "Le catalogue sonore n’est pas configuré dans cette image."
	}
	return pack, ""
}
func (a *App) catalogStatus() soundpack.Status {
	if a.soundpack == nil {
		return soundpack.Status{State: "unavailable", Error: a.catalogError}
	}
	return a.soundpack.Status()
}
