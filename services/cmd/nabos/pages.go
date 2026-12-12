package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/guilhem/nabos/services/internal/config"
	"github.com/guilhem/nabos/services/internal/device"
	"github.com/guilhem/nabos/services/internal/network"
	"github.com/guilhem/nabos/services/internal/pynab"
	"github.com/guilhem/nabos/services/internal/rabbit"
	"github.com/guilhem/nabos/services/internal/soundpack"
	"github.com/guilhem/nabos/services/internal/web"
)

//go:embed ui.html wifi.js diagnostics.js soundpack.js
var uiFS embed.FS

func uiScript(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		b, _ := uiFS.ReadFile(name)
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(b)
	}
}

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{
	"ssid64": func(s network.SSID) string { return base64.StdEncoding.EncodeToString(s) },
	"hm": func(value any) string {
		switch h := value.(type) {
		case config.HM:
			return fmt.Sprintf("%02d:%02d", h.Hour, h.Min)
		case device.HM:
			return fmt.Sprintf("%02d:%02d", h.Hour, h.Min)
		}
		return ""
	},
	"date": func(raw string) string {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return raw
		}
		return t.Format("02/01/2006 15:04 MST")
	},
	"json": func(v any) string { b, _ := json.MarshalIndent(v, "", "  "); return string(b) },
	"days": func() []string {
		return []string{"Lundi", "Mardi", "Mercredi", "Jeudi", "Vendredi", "Samedi", "Dimanche"}
	},
}).ParseFS(uiFS, "ui.html"))

var locales = []string{"fr_FR", "en_US", "en_GB", "de_DE", "es_ES", "it_IT", "ja_JP", "pt_BR"}

type page struct {
	Catalog             soundpack.Status
	Title, Flash, Error string
	Page                string
	Prefix              string
	Auth                bool
	JournalAvailable    bool
	App                 *App
	System              *device.Settings
	Revision            string
	SSHRevision         string
	SystemError         error
	S                   config.Settings
	Preferences         web.Preferences
	Data                map[string]any
}

func (p page) URL(path string) string { return p.Prefix + path }

func (a *App) render(w http.ResponseWriter, r *http.Request, name, title string, data map[string]any) {
	a.renderStatus(w, r, http.StatusOK, name, title, data)
}

func (a *App) renderStatus(w http.ResponseWriter, r *http.Request, status int, name, title string, data map[string]any) {
	active, _, _ := strings.Cut(name, "-")
	p := page{Catalog: a.catalogStatus(), Title: title, Page: active, Prefix: web.Prefix(r), App: a, Auth: a.auth.Valid(r), S: a.store.Get(), Data: data, Flash: r.URL.Query().Get("ok"), Error: r.URL.Query().Get("err")}
	p.JournalAvailable = p.Auth || ((active == "wifi" || active == "setup") && a.store.InitialSetup())
	p.Preferences, _ = a.prefs.Current()
	p.SSHRevision, _ = data["SSHRevision"].(string)
	if status == http.StatusOK {
		revision, settings, err := a.device.ReadConfig(r.Context())
		p.Revision, p.SystemError = revision, err
		if err == nil {
			p.System = &settings
		}
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, p); err != nil {
		slog.Error("template", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// back redirects after a POST with a message.
func back(w http.ResponseWriter, r *http.Request, to string, err error, ok string) {
	q := url.Values{}
	if err != nil {
		q.Set("err", err.Error())
	} else if ok != "" {
		q.Set("ok", ok)
	}
	http.Redirect(w, r, web.Path(r, to)+"?"+q.Encode(), http.StatusSeeOther)
}

func (a *App) routes() http.Handler {
	m := http.NewServeMux()
	journal := systemJournalHandler()
	m.HandleFunc("GET /logs", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if !a.auth.Valid(r) {
			if a.auth.Configured() {
				http.Redirect(w, r, web.Path(r, "/login"), http.StatusSeeOther)
				return
			}
			if !a.store.InitialSetup() {
				http.Error(w, "Créez un mot de passe pour consulter le journal.", http.StatusForbidden)
				return
			}
		}
		journal(w, r)
	})
	m.HandleFunc("GET /healthz", a.healthz)
	m.HandleFunc("GET /setup", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if a.auth.Configured() {
			http.Redirect(w, r, web.Path(r, "/"), http.StatusSeeOther)
			return
		}
		s, ok := a.setupNetwork(w, r)
		if !ok {
			return
		}
		p := a.auth.PresenceStatus()
		if a.auth.Configured() {
			http.Redirect(w, r, web.Path(r, "/"), http.StatusSeeOther)
			return
		}
		a.render(w, r, "setup", "Bienvenue", map[string]any{
			"Presence": p.State, "Diagnostic": a.diagnosticReport(s, p, ""),
		})
	})
	m.HandleFunc("POST /setup", func(w http.ResponseWriter, r *http.Request) {
		if !a.auth.Configured() {
			a.diagnostics.record("password-submit", "")
		}
		if _, ok := a.setupNetwork(w, r); !ok {
			return
		}
		if r.FormValue("password") != r.FormValue("confirm") {
			if !a.auth.Configured() {
				a.diagnostics.setupEvent("password_mismatch")
			}
			back(w, r, "/setup", errors.New("les mots de passe diffèrent"), "")
			return
		}
		tok, err := a.setupAdmin(r)
		if err != nil {
			back(w, r, "/setup", err, "")
			return
		}
		a.auth.SetCookie(w, r, tok)
		http.Redirect(w, r, web.Path(r, "/settings"), http.StatusSeeOther)
	})
	m.HandleFunc("GET /setup/status", a.setupStatus)
	m.HandleFunc("GET /diagnostics.js", uiScript("diagnostics.js"))
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) { a.render(w, r, "login", "Connexion", nil) })
	m.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		tok, err := a.auth.Login(r.FormValue("password"))
		if err != nil {
			back(w, r, "/login", err, "")
			return
		}
		a.auth.SetCookie(w, r, tok)
		http.Redirect(w, r, web.Path(r, "/"), http.StatusSeeOther)
	})
	m.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		a.auth.Logout(r)
		http.Redirect(w, r, web.Path(r, "/login"), http.StatusSeeOther)
	})
	m.HandleFunc("GET /{$}", a.home)
	m.HandleFunc("POST /action", a.action)
	m.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) { a.renderSettings(w, r, nil) })
	m.HandleFunc("POST /settings/preferences", a.savePreferences)
	m.HandleFunc("POST /settings/proxy", a.saveProxy)
	m.HandleFunc("POST /settings/application", a.saveSettings)
	m.HandleFunc("POST /settings/system", a.saveSystemSettings)
	m.HandleFunc("POST /settings/ssh", a.saveSSHKeys)
	m.HandleFunc("POST /settings/voice/install", a.installFrenchVoice)
	m.HandleFunc("POST /settings/voice/preview", a.previewFrenchVoice)
	m.HandleFunc("POST /settings/chatgpt/{action}", a.changeChatGPT)
	a.wifiRoutes(m)
	a.serviceRoutes(m)
	m.HandleFunc("POST /clock", func(w http.ResponseWriter, r *http.Request) {
		t, err := time.ParseInLocation("2006-01-02T15:04", r.FormValue("now"), a.location())
		if err != nil || t.Year() < 2024 || t.Year() > 2100 {
			back(w, r, "/settings", errors.New("date et heure invalides"), "")
			return
		}
		back(w, r, "/settings", a.SetClock(t), "Heure réglée")
	})
	m.HandleFunc("POST /password", func(w http.ResponseWriter, r *http.Request) {
		err := a.auth.ChangePassword(r.FormValue("old"), r.FormValue("password"))
		if err == nil {
			http.Redirect(w, r, web.Path(r, "/login?ok=Mot+de+passe+modifi%C3%A9"), http.StatusSeeOther)
			return
		}
		back(w, r, "/settings", err, "")
	})
	a.updateRoutes(m)
	m.HandleFunc("GET /tags", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		tag := a.lastTag
		a.mu.Unlock()
		var payload map[string]any
		if tag != nil {
			payload = tag.payload()
		}
		a.render(w, r, "tags", "Étiquettes", map[string]any{"Tag": payload, "Books": pynab.Books(a.env.SoundsDirs), "Languages": pynab.Languages, "SurpriseKinds": pynab.SurpriseKinds})
	})
	m.HandleFunc("POST /tags/write", a.writeTag)
	m.HandleFunc("GET /sounds", func(w http.ResponseWriter, r *http.Request) {
		a.render(w, r, "sounds", "Sons", map[string]any{"Sounds": a.userSounds()})
	})
	m.HandleFunc("POST /sounds/upload", a.uploadSound)
	m.HandleFunc("GET /soundpack.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		b, _ := uiFS.ReadFile("soundpack.js")
		_, _ = w.Write(b)
	})
	m.HandleFunc("GET /soundpack/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(a.catalogStatus())
	})
	m.HandleFunc("POST /soundpack/install", func(w http.ResponseWriter, r *http.Request) {
		// This route is protected by the same session and same-origin middleware as uploads.
		if a.soundpack == nil {
			http.Error(w, a.catalogError, http.StatusServiceUnavailable)
			return
		}
		a.soundpack.Start()
		http.Redirect(w, r, web.Path(r, "/sounds"), http.StatusSeeOther)
	})
	m.HandleFunc("POST /sounds/delete", func(w http.ResponseWriter, r *http.Request) {
		name, err := soundName(r.FormValue("name"))
		if err == nil {
			err = os.Remove(filepath.Join(a.userSoundDir(), name))
		}
		back(w, r, "/sounds", err, "Son supprimé")
	})
	return a.proxy.Middleware(a.prefs.Middleware(a.auth.Middleware(m, "/setup", "/setup/status", "/diagnostics.js", "/logs", "/login", "/healthz", "/services/mastodon/callback", "/wifi", "/wifi/", "/wifi.js")))
}

func (a *App) renderSettings(w http.ResponseWriter, r *http.Request, messages map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	_, clk := a.clockQuality()
	sshRevision, keys, sshErr := a.readSSHKeys()
	addresses, proxyErr := a.proxy.Current()
	prefs, prefsErr := a.prefs.Current()
	data := map[string]any{"Locales": locales, "Voice": a.voiceSupported(), "VoiceOn": a.voiceEnabled(),
		"FrenchVoice": a.frenchVoiceStatus(),
		"SSHRevision": sshRevision, "SSHKeys": keys, "SSHError": sshErr,
		"Clock": clk, "Now": a.clockNow().In(a.location()).Format("2006-01-02T15:04"),
		"ProxyAddresses": addresses, "ProxyError": proxyErr,
		"Preferences": prefs, "PreferencesError": prefsErr, "AllowedDomains": strings.Join(prefs.AllowedDomains, "\n")}
	status, err := a.net.ReadStatus(r.Context())
	if err != nil {
		status.Mode = "unavailable"
	}
	presence := a.auth.PresenceStatus()
	presence.State = ""
	data["Diagnostic"] = a.diagnosticReport(status, presence, "")
	if web.Scheme(r) == "https" {
		if cookie, err := r.Cookie(web.CookieName); err == nil {
			status, err := a.chatGPT.Status(cookie.Value)
			data["ChatGPT"], data["ChatGPTUnavailable"] = status, err != nil
		}
	}
	for key, value := range messages {
		data[key] = value
	}
	a.render(w, r, "settings", "Réglages", data)
}

func (a *App) saveProxy(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 1 || len(r.PostForm["trusted_proxies"]) != 1 {
		http.Error(w, "formulaire de proxy invalide", http.StatusBadRequest)
		return
	}
	addresses := r.PostForm["trusted_proxies"][0]
	if len(addresses) > web.MaxProxyAddresses {
		http.Error(w, "liste de proxies trop longue", http.StatusBadRequest)
		return
	}
	applied, err := a.proxy.Save(strings.TrimSpace(addresses))
	if err != nil {
		slog.Error("save proxy configuration", "applied", applied, "err", err)
	}
	flash := ""
	if applied {
		flash = "Accès via le proxy enregistré et appliqué."
		err = nil // A durability warning remains visible through ProxyError.
	} else if err != nil {
		err = fmt.Errorf("configuration non enregistrée : %w", err)
	}
	a.renderSettings(w, r, map[string]any{"ProxyFlash": flash, "ProxySaveError": err})
}

func (a *App) savePreferences(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 3 || len(r.PostForm["rabbit_name"]) != 1 || len(r.PostForm["allowed_domains"]) != 1 || len(r.PostForm["session_hours"]) != 1 {
		http.Error(w, "formulaire de préférences invalide", http.StatusBadRequest)
		return
	}
	hours, err := strconv.Atoi(r.PostForm.Get("session_hours"))
	if err != nil {
		http.Error(w, "durée de connexion invalide", http.StatusBadRequest)
		return
	}
	value := web.Preferences{Name: r.PostForm.Get("rabbit_name"), SessionHours: hours}
	for _, domain := range strings.Split(r.PostForm.Get("allowed_domains"), "\n") {
		if domain = strings.TrimSpace(domain); domain != "" {
			value.AllowedDomains = append(value.AllowedDomains, domain)
		}
	}
	a.haMu.Lock()
	old, _ := a.prefs.Current()
	applied, err := a.prefs.Save(value)
	flash := ""
	if applied {
		current, _ := a.prefs.Current()
		if current.Name != old.Name {
			a.startHALocked()
		}
		flash = "Nom et accès web enregistrés. La durée s’applique aux nouvelles connexions."
		err = nil // A durability warning remains visible through PreferencesError.
	} else if err != nil {
		err = fmt.Errorf("préférences non enregistrées : %w", err)
	}
	a.haMu.Unlock()
	a.renderSettings(w, r, map[string]any{"PreferencesFlash": flash, "PreferencesSaveError": err})
}

func (a *App) healthz(w http.ResponseWriter, r *http.Request) {
	if !web.Loopback(r) {
		http.NotFound(w, r)
		return
	}
	state, initialized := a.rabbit.State()
	hardware := state.HardwareReady()
	engine := initialized && a.rabbit.Ready()
	var deviceReady bool
	deviceReady = a.device.Property(r.Context(), "Manager", "Ready", &deviceReady) == nil && deviceReady
	w.Header().Set("Content-Type", "application/json")
	if !engine || !deviceReady || !hardware {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(map[string]any{"hardware": hardware, "device": deviceReady, "engine": engine, "version": a.env.Version})
}

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	state, online := a.rabbit.State()
	_, clk := a.clockQuality()
	_, forecast, wxErr := a.currentWeather()
	a.mu.Lock()
	data := map[string]any{
		"Rabbit": state, "Online": online && a.rabbit.Ready(), "Network": a.network,
		"Forecast": forecast, "WeatherError": wxErr, "HA": a.ha.Connected(), "HAError": a.haErr,
		"Recovered": a.store.Recovered, "Version": a.env.Version, "Clock": clk,
	}
	a.mu.Unlock()
	data["Voice"] = a.voiceEnabled()
	data["Now"] = a.clockNow().In(a.location()).Format("15:04")
	data["Update"] = a.proposedUpdate()
	a.render(w, r, "home", "Nabaztag", data)
}

func (a *App) action(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var err error
	msg := "C'est parti !"
	switch r.FormValue("name") {
	case "time":
		err = a.sayTime()
	case "weather_today":
		a.announceWeather(0)
	case "weather_tomorrow":
		a.announceWeather(1)
	case "sleep":
		a.setOverride(true)
	case "wakeup":
		a.setOverride(false)
	case "cancel":
		if a.stopInteraction() {
			a.stopRadio()
		} else {
			a.stopRadio()
			err = a.do(ctx, rabbit.Command{Action: rabbit.Cancel}, 5*time.Second)
		}
	case "test_ears", "test_leds":
		err = a.do(ctx, rabbit.Command{Action: rabbit.Test, Test: strings.TrimPrefix(r.FormValue("name"), "test_")}, 60*time.Second)
		msg = "Test réussi"
	case "play":
		res := r.FormValue("resource")
		err = a.do(ctx, rabbit.Command{Action: rabbit.Play, Cancelable: true, Sequence: []rabbit.Item{{Audio: []string{res}}}}, 5*time.Minute)
		msg = "Son joué"
	case "reboot":
		err = a.device.Reboot(ctx)
		msg = "Redémarrage…"
	case "poweroff":
		err = a.device.PowerOff(ctx)
		msg = "Extinction…"
	default:
		err = errors.New("action inconnue")
	}
	to := r.FormValue("back")
	if to != "/sounds" && to != "/updates" {
		to = "/"
	}
	back(w, r, to, err, msg)
}

func parseHM(s string) (config.HM, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return config.HM{}, fmt.Errorf("heure invalide %q", s)
	}
	return config.HM{Hour: t.Hour(), Min: t.Minute()}, nil
}

func atoi(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("nombre invalide %q", s)
	}
	return n, nil
}

func (a *App) saveSettings(w http.ResponseWriter, r *http.Request) {
	f := r.FormValue
	old := a.store.Get()
	place := old.Weather
	if loc := strings.TrimSpace(f("location")); loc != old.Weather.Location {
		place.Location, place.Latitude, place.Longitude = "", 0, 0
		if loc != "" {
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			settings, err := a.systemSettings(r.Context())
			if err != nil {
				cancel()
				back(w, r, "/settings", err, "")
				return
			}
			lang, _, _ := strings.Cut(settings.Locale, "_")
			p, err := a.wx.Geocode(ctx, loc, lang)
			cancel()
			if err != nil {
				back(w, r, "/settings", fmt.Errorf("lieu introuvable (%v)", err), "")
				return
			}
			place.Location, place.Latitude, place.Longitude = p.Label, p.Latitude, p.Longitude
		}
	}
	st, err := a.store.Update(func(s *config.Settings) error {
		var err error
		c := &s.Clock
		c.Chime, c.SleepSounds, c.PerDay = f("chime") == "on", f("sleep_sounds") == "on", f("per_day") == "on"
		if c.Wakeup, err = parseHM(f("wakeup")); err != nil {
			return err
		}
		if c.Sleep, err = parseHM(f("sleep")); err != nil {
			return err
		}
		for i := range c.Days {
			if c.Days[i].Wakeup, err = parseHM(f(fmt.Sprintf("wakeup_%d", i))); err != nil {
				return err
			}
			if c.Days[i].Sleep, err = parseHM(f(fmt.Sprintf("sleep_%d", i))); err != nil {
				return err
			}
		}
		s.Weather.Location, s.Weather.Latitude, s.Weather.Longitude = place.Location, place.Latitude, place.Longitude
		s.Weather.Unit, s.Weather.Animation = f("unit"), f("animation")
		if s.Weather.Frequency, err = atoi(f("frequency")); err != nil {
			return err
		}
		h := &s.HomeAssistant
		h.Enabled, h.Host, h.Username, h.Prefix = f("ha_enabled") == "on", strings.TrimSpace(f("ha_host")), f("ha_username"), strings.TrimSpace(f("ha_prefix"))
		if h.Port, err = atoi(f("ha_port")); err != nil {
			return err
		}
		if pw := f("ha_password"); pw != "" {
			h.Password = pw
		}
		return nil
	})
	if err != nil {
		back(w, r, "/settings", err, "")
		return
	}
	if st.Weather != old.Weather {
		if weatherPlace(st.Weather) != weatherPlace(old.Weather) {
			a.pushInfos() // Clear previous location's LEDs before the next network request.
		}
		kick(a.weatherKick)
		kick(a.airKick)
	}
	if st.HomeAssistant != old.HomeAssistant {
		a.startHA()
	}
	kick(a.clockKick)
	back(w, r, "/settings", nil, "Réglages enregistrés")
}

// Original one-byte clock and weather tag variants.
var tagKinds = map[string]struct {
	App  string
	Data string
}{
	"clock_sleep":      {"clock", "\x00"},
	"clock_wakeup":     {"clock", "\x01"},
	"weather_today":    {"weather", "\x01"},
	"weather_tomorrow": {"weather", "\x02"},
}

func (a *App) writeTag(w http.ResponseWriter, r *http.Request) {
	kindName := r.FormValue("kind")
	kind, ok := tagKinds[kindName]
	a.mu.Lock()
	tag := a.lastTag
	a.mu.Unlock()
	if tag == nil {
		back(w, r, "/tags", errors.New("posez d'abord une étiquette sur le lapin"), "")
		return
	}
	var association *config.TagAction
	if !ok {
		var err error
		kind.App = kindName
		switch kindName {
		case "taichi", "airquality":
		case "eightball", "surprise":
			kind.Data, err = pynab.Encode(kindName, r.FormValue("language"), r.FormValue("surprise_kind"))
		case "book":
			kind.Data, err = pynab.BookTag(r.FormValue("voice"), r.FormValue("isbn"))
		case "radio", "ifttt", "webhook":
			kind.Data = "DATA_IN_LOCAL_DB"
			association = &config.TagAction{App: kindName, Value: strings.TrimSpace(r.FormValue("value"))}
			check := a.store.Get()
			check.Tags[tag.UID] = *association
			err = check.Validate()
		default:
			err = errors.New("application d'étiquette inconnue")
		}
		if err != nil {
			back(w, r, "/tags", err, "")
			return
		}
	}
	if r.FormValue("mode") == "associate" {
		if association == nil || tag.App != kind.App || tag.Support != "formatted" {
			back(w, r, "/tags", errors.New("choisissez l'application déjà inscrite sur l'étiquette (radio, IFTTT ou webhook)"), "")
			return
		}
		_, err := a.store.Update(func(s *config.Settings) error { s.Tags[tag.UID] = *association; return nil })
		back(w, r, "/tags", err, "Association enregistrée")
		return
	}
	picture, _ := strconv.Atoi(r.FormValue("picture"))
	appID, err := pynab.TagAppID(kind.App)
	if err == nil {
		err = a.do(r.Context(), rabbit.Command{Action: rabbit.RfidWrite, Tag: &rabbit.TagWrite{
			Tech: tag.Tech, UID: tag.RawUID, Picture: uint8(max(0, min(picture, 255))), App: appID, Data: []byte(kind.Data), Timeout: 20,
		}}, 30*time.Second)
	}
	if err == nil {
		_, err = a.store.Update(func(s *config.Settings) error {
			if association != nil {
				s.Tags[tag.UID] = *association
			} else {
				delete(s.Tags, tag.UID)
			}
			return nil
		})
	}
	back(w, r, "/tags", err, "Étiquette écrite")
}

// User sounds live in <data>/media/sounds/user and play as "user/<name>".

func (a *App) userSoundDir() string { return filepath.Join(a.env.DataDir, "media", "sounds", "user") }

var soundNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}\.(mp3|wav)$`)

func soundName(name string) (string, error) {
	if !soundNameRe.MatchString(name) {
		return "", errors.New("nom de fichier invalide (lettres, chiffres, - et _, .mp3 ou .wav)")
	}
	return name, nil
}

func (a *App) userSounds() []string {
	entries, _ := os.ReadDir(a.userSoundDir())
	var out []string
	for _, e := range entries {
		if soundNameRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func sniffAudio(head []byte, ext string) bool {
	if ext == ".wav" {
		return len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE"
	}
	return len(head) >= 3 && (string(head[:3]) == "ID3" || head[0] == 0xFF && head[1]&0xE0 == 0xE0)
}

func (a *App) uploadSound(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	file, hdr, err := r.FormFile("file")
	if err != nil {
		back(w, r, "/sounds", errors.New("fichier manquant ou trop gros (10 Mo max)"), "")
		return
	}
	defer file.Close()
	name, err := soundName(strings.ReplaceAll(filepath.Base(hdr.Filename), " ", "_"))
	if err != nil {
		back(w, r, "/sounds", err, "")
		return
	}
	data, err := io.ReadAll(file)
	if err != nil || !sniffAudio(data, filepath.Ext(name)) {
		back(w, r, "/sounds", errors.New("ce fichier n'est pas un MP3 ou un WAV"), "")
		return
	}
	dir := a.userSoundDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		back(w, r, "/sounds", err, "")
		return
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err == nil {
		_, err = tmp.Write(data)
		if err == nil {
			err = tmp.Chmod(0o640)
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), filepath.Join(dir, name))
		}
		os.Remove(tmp.Name())
	}
	back(w, r, "/sounds", err, "Son ajouté")
}

func (a *App) saveSystemSettings(w http.ResponseWriter, r *http.Request) {
	revision, settings, err := a.device.ReadConfig(r.Context())
	if err == nil && revision != r.FormValue("revision") {
		err = errors.New("réglages système modifiés, rechargez la page")
	}
	if err == nil {
		settings.Locale, settings.Timezone = r.FormValue("locale"), strings.TrimSpace(r.FormValue("timezone"))
		volume, parseErr := strconv.ParseUint(r.FormValue("volume"), 10, 32)
		err = parseErr
		if err == nil {
			settings.Volume = uint32(volume)
			settings.VoiceEnabled = r.FormValue("voice") == "on"
			_, err = a.device.UpdateConfig(r.Context(), revision, settings)
		}
	}
	if err == nil {
		a.publishSettings(r.Context())
		kick(a.clockKick)
	}
	back(w, r, "/settings", err, "Réglages système enregistrés")
}
