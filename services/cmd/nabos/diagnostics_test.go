package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/guilhem/nabos/services/internal/network"
)

func TestSetupDiagnosticsArePassiveAndShareable(t *testing.T) {
	core := wifiTestBus(t)
	a := testApp(t)
	h := a.routes()
	ready := network.Status{
		Mode: "client", Ready: true, Phase: "succeeded", Generation: "private-generation",
		Address: "192.0.2.10", SSID: network.SSID("private-network"), ProfileUUID: testProfile, Error: "private-error",
	}
	core.mu.Lock()
	core.status = ready
	core.mu.Unlock()
	hotspot := network.Status{Mode: "hotspot", Address: hotspotAddress}
	a.diagnostics.observeNetwork(hotspot, 120)
	a.diagnostics.observeNetwork(hotspot, 125)
	failed := ready
	failed.Phase, failed.Error = "failed", "wifi-authentication-failed"
	a.diagnostics.observeNetwork(failed, 127)
	failed.Error = "private-error"
	a.diagnostics.observeNetwork(failed, 145)
	a.diagnostics.confirmWiFi()

	status := func(want string) string {
		t.Helper()
		w := serviceRequest(h, "GET", "/setup/status", nil, nil)
		var data struct {
			Presence   string
			Diagnostic string
		}
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Presence != want {
			t.Fatalf("want %s, got %d %s", want, w.Code, w.Body)
		}
		for _, private := range []string{ready.Address, ready.SSID.String(), ready.ProfileUUID, ready.Error, ready.Generation, coreLease, hotspotAddress} {
			if strings.Contains(data.Diagnostic, private) {
				t.Fatalf("private value in the diagnostic: %q", private)
			}
		}
		return data.Diagnostic
	}

	status("inactive")
	freshDown(t, a)
	if a.auth.Present() {
		t.Fatal("reading the diagnostic armed password setup")
	}
	if w := serviceRequest(h, "GET", "/setup", nil, nil); w.Code != http.StatusOK {
		t.Fatal("open password setup", w.Code)
	}
	report := status("waiting")
	for _, line := range []string{"Hotspot observé par NabOS : +120 s", "reçue pour la connexion de première installation", "connexion réussie", "confirmation inactive", "reason=wifi-authentication-failed", "reason=unknown"} {
		if !strings.Contains(report, line) {
			t.Fatalf("missing %q in %q", line, report)
		}
	}
	if strings.Count(report, "] hotspot-observed") != 1 {
		t.Fatal("duplicate observation of the first hotspot", report)
	}
	freshDown(t, a)
	status("confirmed")
	core.mu.Lock()
	core.status.Generation = "new-generation"
	core.mu.Unlock()
	status("network_changed")
	if !a.auth.Present() {
		t.Fatal("reading the diagnostic changed the proof")
	}
	pw := url.Values{"password": {"carotte-42"}, "confirm": {"carotte-42"}}
	if w := serviceRequest(h, "POST", "/setup", pw, nil); w.Header().Get("Location") == "/settings" || a.auth.Configured() {
		t.Fatal("outdated proof created an administrator")
	}
	if report := status("waiting"); !strings.Contains(report, "validation refusée") || !strings.Contains(report, "réinitialisée après un changement de réseau") {
		t.Fatal("refusal or its cause missing from diagnostic", report)
	}
	freshDown(t, a)
	w := serviceRequest(h, "POST", "/setup", pw, nil)
	if w.Header().Get("Location") != "/settings" || !a.auth.Configured() {
		t.Fatal("new proof failed to create an administrator", w.Code)
	}
	if w := serviceRequest(h, "GET", "/setup/status", nil, nil); w.Code != http.StatusNotFound {
		t.Fatal("diagnostic endpoint stayed public", w.Code)
	}
	serviceRequest(h, "POST", "/setup", url.Values{"password": {"another-secret"}, "confirm": {"typo"}}, nil)
	settings := serviceRequest(h, "GET", "/settings", nil, w.Result().Cookies()[0])
	if settings.Code != http.StatusOK || !strings.Contains(settings.Body.String(), "mot de passe créé") {
		t.Fatal("settings lost the installation history", settings.Code)
	}
	history := settings.Body.String()
	if strings.Contains(history, "password_mismatch") || strings.Contains(history, "another-secret") {
		t.Fatal("anonymous setup request altered the completed installation history")
	}
	for _, step := range []string{
		"] password-presence armed", "] button-press accepted", "] password-submit",
		"] password-setup network_changed", "] password-presence armed", "] password-setup no_presence",
		"] button-press accepted", "] password-submit", "] password-setup configured",
	} {
		_, rest, found := strings.Cut(history, step)
		if !found {
			t.Fatalf("missing or out-of-order setup event %q", step)
		}
		history = rest
	}
}

func TestDiagnosticMonitorIgnoresSupersededNetworkEvents(t *testing.T) {
	core := wifiTestBus(t)
	a := testApp(t)
	stale := network.Status{Mode: "hotspot", Address: hotspotAddress, Phase: "idle", Generation: "old"}
	initial := network.Status{Mode: "client", Ready: true, Phase: "idle", Generation: "current"}
	next := initial
	next.Phase = "succeeded"
	// This signal is received before the initial Get reply, even though its
	// handler cannot run until the refresh completes.
	core.mu.Lock()
	core.status = initial
	core.beforeStatusReply = func() {
		_ = core.system.Conn.Emit(network.Path, network.Interface+".Changed", stale)
	}
	core.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.deviceLoop(ctx)
	}()
	defer func() { cancel(); <-done }()
	hasEvent := func(want string) bool {
		a.diagnostics.mu.Lock()
		defer a.diagnostics.mu.Unlock()
		return slices.ContainsFunc(a.diagnostics.events, func(event diagnosticEvent) bool {
			return event.kind == "network" && event.detail == want
		})
	}
	waitForEvent := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !hasEvent(want) {
			if time.Now().After(deadline) {
				t.Fatal("missing network event", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitForEvent("mode=client phase=idle ready=true")
	if err := core.system.Conn.Emit(network.Path, network.Interface+".Changed", next); err != nil {
		t.Fatal(err)
	}
	waitForEvent("mode=client phase=succeeded ready=true")
	if hasEvent("mode=hotspot phase=idle ready=false generation_changed=true") {
		t.Fatal("superseded signal introduced a bogus hotspot transition")
	}
}

func TestDiagnosticHistoryKeepsRecentEvents(t *testing.T) {
	a := testApp(t)
	for i := range diagnosticHistory + 3 {
		a.diagnostics.record("example-event", fmt.Sprintf("sample=%02d", i))
	}
	report := a.diagnosticReport(network.Status{}, a.auth.PresenceStatus(), "")
	if n := strings.Count(report, "] example-event "); n != diagnosticHistory ||
		!strings.Contains(report, "3 événements plus anciens omis") ||
		strings.Contains(report, "sample=02") ||
		!strings.Contains(report, "sample=03") ||
		!strings.Contains(report, fmt.Sprintf("sample=%02d", diagnosticHistory+2)) {
		t.Fatal("history is not bounded or lost recent events", report)
	}
}

func TestHotspotDiagnosticsWhenDeviceCoreIsUnavailable(t *testing.T) {
	core := wifiTestBus(t)
	a := testApp(t)
	h := a.routes()
	core.mu.Lock()
	core.unavailable = true
	core.mu.Unlock()
	onHotspot := wifiRequest(h, "GET", "/wifi", nil, nil, hotspotAddress, "", false)
	if onHotspot.Code != http.StatusServiceUnavailable || !strings.Contains(onHotspot.Body.String(), "diagnostic-report") {
		t.Fatal("hotspot lost troubleshooting page", onHotspot.Code)
	}
	for _, w := range []struct{ method, path, local string }{
		{"GET", "/wifi", "192.0.2.10"},
		{"GET", "/wifi/status", hotspotAddress},
		{"POST", "/wifi/reserve", hotspotAddress},
	} {
		response := wifiRequest(h, w.method, w.path, nil, nil, w.local, "http://10.41.0.1", false)
		if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "diagnostic-report") {
			t.Fatalf("scope of fallback expanded for %s %s on %s: %d", w.method, w.path, w.local, response.Code)
		}
	}
}
