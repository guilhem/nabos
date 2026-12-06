package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/guilhem/nabos/services/internal/network"
	"github.com/guilhem/nabos/services/internal/web"
	"golang.org/x/sys/unix"
)

type setupDiagnostics struct {
	mu                sync.Mutex
	hotspotAt         uint64
	wifiConfirmed     bool
	wifiPhase         string
	setupInterruption string
	setupResult       string
	lastNetwork       string
	generation        string
	attempt           uint64
	button            string
	events            []diagnosticEvent
	discarded         uint64
}

const diagnosticHistory = 48

type diagnosticEvent struct {
	ms           uint64
	kind, detail string
}

func monotonicMillis() uint64 {
	var now unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &now) != nil || now.Nano() <= 0 {
		return 0
	}
	return uint64(now.Nano() / int64(time.Millisecond))
}

// Only pass fixed diagnostic codes and normalized device state. Both outputs are shareable.
func (d *setupDiagnostics) record(kind, detail string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.recordLocked(kind, detail)
}

func (d *setupDiagnostics) recordLocked(kind, detail string) {
	event := diagnosticEvent{monotonicMillis(), kind, detail}
	if len(d.events) == diagnosticHistory {
		copy(d.events, d.events[1:])
		d.events[len(d.events)-1] = event
		d.discarded++
	} else {
		d.events = append(d.events, event)
	}
	slog.Info("setup diagnostic", "event", kind, "detail", detail, "uptime_ms", event.ms)
}

func (d *setupDiagnostics) observeButton(available, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := "unknown"
	if known && available {
		state = "available"
	} else if known {
		state = "unavailable"
	}
	if d.button != state {
		d.button = state
		d.recordLocked("button", state)
	}
}

func monotonicSeconds() uint64 {
	return monotonicMillis() / 1000
}

func (d *setupDiagnostics) observeNetwork(s network.Status, seconds uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hotspotAt == 0 && s.Mode == "hotspot" && s.Address == hotspotAddress {
		d.hotspotAt = seconds
		d.recordLocked("hotspot-observed", "")
	}
	switch s.Phase {
	case "connecting", "succeeded", "failed", "cancelled":
		d.wifiPhase = s.Phase
	}
	mode, phase := "unknown", "unknown"
	if networkLabels[s.Mode] != "" {
		mode = s.Mode
	}
	if s.Phase == "idle" || wifiPhaseLabels[s.Phase] != "" {
		phase = s.Phase
	}
	status := fmt.Sprintf("mode=%s phase=%s ready=%t", mode, phase, s.Ready)
	if phase == "failed" {
		status += " reason=" + wifiFailureCode(s.Error)
	}
	if status != d.lastNetwork || s.Generation != d.generation || s.AttemptID != d.attempt {
		detail := status
		if d.generation != "" && s.Generation != d.generation {
			detail += " generation_changed=true"
		}
		d.lastNetwork, d.generation, d.attempt = status, s.Generation, s.AttemptID
		d.recordLocked("network", detail)
	}
}

func wifiFailureCode(errorCode string) string {
	switch errorCode {
	case "wifi-authentication-failed", "no-address", "activation-failed", "connection-timeout", "connection-lost", "checkpoint-expired", "commit-unconfirmed":
		return errorCode
	default:
		return "unknown"
	}
}

func (d *setupDiagnostics) confirmWiFi() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wifiConfirmed = true
	d.recordLocked("wifi-confirmation", "accepted")
}

func (d *setupDiagnostics) setupEvent(event string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch event {
	case "no_presence", "configured", "password_mismatch", "invalid_password", "commit_failed", "already_configured":
		d.setupResult = event
	default:
		d.setupInterruption = event
	}
	d.recordLocked("password-setup", event)
}

func (a *App) diagnosticReport(s network.Status, p web.PresenceStatus, wifiConfirmation string) string {
	a.diagnostics.mu.Lock()
	hotspotAt, wifiConfirmed, wifiPhase := a.diagnostics.hotspotAt, a.diagnostics.wifiConfirmed, a.diagnostics.wifiPhase
	button := a.diagnostics.button
	setupInterruption, setupResult := a.diagnostics.setupInterruption, a.diagnostics.setupResult
	events, discarded := append([]diagnosticEvent(nil), a.diagnostics.events...), a.diagnostics.discarded
	a.diagnostics.mu.Unlock()

	var report strings.Builder
	fmt.Fprintf(&report, "NabOS %s\n", a.env.Version)
	mode := diagnosticLabel(s.Mode, networkLabels)
	if s.Mode == "client" && !s.Ready {
		mode = "client Wi-Fi en attente"
	}
	fmt.Fprintf(&report, "Réseau : %s\n", mode)
	if hotspotAt == 0 {
		fmt.Fprintln(&report, "Hotspot observé par NabOS : instant inconnu")
	} else {
		fmt.Fprintf(&report, "Hotspot observé par NabOS : +%d s depuis le démarrage de Linux\n", hotspotAt)
	}
	if wifiConfirmation == "" && wifiConfirmed {
		wifiConfirmation = "reçue pour la connexion de première installation"
	}
	if wifiConfirmation != "" {
		fmt.Fprintf(&report, "Confirmation Wi-Fi : %s\n", wifiConfirmation)
	}
	if wifiPhaseLabels[s.Phase] != "" {
		wifiPhase = s.Phase
	}
	fmt.Fprintf(&report, "Dernière phase Wi-Fi : %s\n", diagnosticLabel(wifiPhase, wifiPhaseLabels))
	fmt.Fprintf(&report, "Bouton : %s\n", diagnosticLabel(button, buttonLabels))
	if p.State != "" {
		fmt.Fprintf(&report, "Confirmation du mot de passe : %s\n", diagnosticLabel(p.State, presenceLabels))
	}
	if p.LastPress != "" {
		fmt.Fprintf(&report, "Dernier appui reçu par NabOS : %s", diagnosticLabel(p.LastPress, pressLabels))
		if p.LastPressAt != 0 {
			fmt.Fprintf(&report, " (+%d s)", p.LastPressAt/uint64(time.Second))
		}
		fmt.Fprintln(&report)
	}
	if setupInterruption != "" {
		fmt.Fprintf(&report, "Dernière interruption de la confirmation : %s\n", diagnosticLabel(setupInterruption, setupEventLabels))
	}
	if setupResult != "" {
		fmt.Fprintf(&report, "Dernière validation du mot de passe : %s\n", diagnosticLabel(setupResult, setupEventLabels))
	}
	if len(events) > 0 {
		fmt.Fprintln(&report, "\nÉvénements depuis le démarrage du service (temps depuis le démarrage de Linux)")
		if discarded > 0 {
			fmt.Fprintf(&report, "%d événements plus anciens omis\n", discarded)
		}
		for _, event := range events {
			fmt.Fprintf(&report, "[+%d.%03d s] %s", event.ms/1000, event.ms%1000, event.kind)
			if event.detail != "" {
				fmt.Fprintf(&report, " %s", event.detail)
			}
			fmt.Fprintln(&report)
		}
	}
	return strings.TrimSpace(report.String())
}

func diagnosticLabel(value string, labels map[string]string) string {
	if label := labels[value]; label != "" {
		return label
	}
	return "inconnu"
}

var networkLabels = map[string]string{
	"hotspot": "hotspot", "client": "client Wi-Fi connecté", "reconnecting": "reconnexion", "unavailable": "indisponible",
}

var buttonLabels = map[string]string{"available": "disponible", "unavailable": "indisponible"}

var wifiPhaseLabels = map[string]string{
	"connecting": "connexion en cours", "succeeded": "connexion réussie", "failed": "connexion échouée", "cancelled": "tentative annulée",
}

var presenceLabels = map[string]string{
	"inactive": "en attente d’ouverture de la page", "waiting": "en attente d’un appui", "confirmed": "appui confirmé",
	"expired": "confirmation expirée", "network_changed": "réseau modifié, nouvel appui requis", "unavailable": "indisponible",
}

var pressLabels = map[string]string{
	"accepted": "accepté", "not_armed": "ignoré, confirmation inactive", "before_arm": "ignoré, appui trop tôt",
	"missing_timestamp": "ignoré, horodatage absent", "clock_unavailable": "ignoré, horloge indisponible",
	"future": "ignoré, horodatage dans le futur", "stale": "ignoré, appui trop ancien", "out_of_order": "ignoré, appui déjà traité ou dépassé",
}

var setupEventLabels = map[string]string{
	"network_unavailable": "réseau indisponible", "network_changed": "confirmation réinitialisée après un changement de réseau",
	"clock_unavailable": "horloge de confirmation indisponible", "no_presence": "validation refusée, confirmation absente ou expirée",
	"guard_failed": "réseau impossible à confirmer lors de la validation", "configured": "mot de passe créé",
	"password_mismatch": "les mots de passe diffèrent", "invalid_password": "mot de passe invalide",
	"commit_failed": "enregistrement du mot de passe non confirmé", "already_configured": "un mot de passe existe déjà",
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
}

func (a *App) setupStatus(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if a.auth.Configured() {
		http.NotFound(w, r)
		return
	}
	s, err := a.net.ReadStatus(r.Context())
	a.wifiMu.Lock()
	defer a.wifiMu.Unlock()
	if a.auth.Configured() {
		http.NotFound(w, r)
		return
	}
	p := a.auth.PresenceStatus()
	switch {
	case err != nil || s.Mode == "unavailable":
		s.Mode = "unavailable"
		p.State = "unavailable"
	case !s.ClientReady() || s.Phase == "connecting" || (a.setupGeneration != "" && s.Generation != a.setupGeneration):
		p.State = "network_changed"
	}
	wifiJSON(w, map[string]any{"presence": p.State, "diagnostic": a.diagnosticReport(s, p, "")})
}
