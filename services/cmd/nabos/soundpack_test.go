package main

import (
	"github.com/guilhem/nabos/services/internal/network"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSoundpackSetupAndAuthenticatedInstall(t *testing.T) {
	// The Go-only Nix build receives services/, not the repository's asset tree.
	lock := filepath.Join(t.TempDir(), "lock.json")
	digest := "sha256:" + strings.Repeat("a", 64)
	if err := os.WriteFile(lock, []byte(`{"repository":"example.org/demo/sounds","manifestDigest":"`+digest+`","layerDigest":"`+digest+`","layerSize":123}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NABOS_SOUNDPACK_LOCK", lock)
	core := wifiTestBus(t)
	core.mu.Lock()
	core.status = network.Status{Mode: "client", Ready: true, Generation: "network:1", Address: "192.0.2.10", Phase: "idle"}
	core.mu.Unlock()
	a := testApp(t)
	h := a.routes()
	trustIngress(t, a)
	setup := ingressRequest(h, "GET", "/setup", nil)
	if !strings.Contains(setup.Body.String(), "bibliothèque sonore") {
		t.Fatalf("catalog missing from first-run setup: %d %v %.400s", setup.Code, setup.Header(), setup.Body.String())
	}
	w := ingressRequest(h, "POST", "/soundpack/install", url.Values{})
	if w.Code == http.StatusOK || a.catalogStatus().State != "missing" {
		t.Fatal("anonymous install was accepted")
	}
	cookie := serviceSession(t, a)
	home := ingressRequest(h, "GET", "/", nil, cookie)
	if !strings.Contains(home.Body.String(), "Télécharger les sons") {
		t.Fatal("catalog action missing from home")
	}
	w = ingressRequest(h, "POST", "/soundpack/install", url.Values{}, cookie)
	if w.Code != 303 || a.catalogStatus().State != "downloading" {
		t.Fatalf("install: %d / %s", w.Code, a.catalogStatus().State)
	}
}
func TestSoundpackVolatileDisk(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".volatile"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if m, why := openSoundpack(filepath.Join(root, "nabos")); m != nil || !strings.Contains(why, "persistant") {
		t.Fatalf("volatile storage: %v %q", m, why)
	}
}
