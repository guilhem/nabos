package soundpack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testLayerMediaType = "application/vnd.oci.image.layer.v1.tar+gzip"

type registryFixture struct {
	server           *httptest.Server
	layer            []byte
	manifest         []byte
	layerDigest      string
	manifestDigest   string
	manifestOverride string
	blobOverride     []byte
	manifestGets     atomic.Int32
	blobGets         atomic.Int32
}

func makeLayer(t *testing.T, entries []tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA {
			if _, err := tw.Write([]byte("sound-data")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func newRegistry(t *testing.T, layer []byte) *registryFixture {
	t.Helper()
	f := &registryFixture{layer: layer}
	f.layerDigest = digest(layer)
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("service") != "mock-registry" || r.URL.Query().Get("scope") != "repository:owner/repo:pull" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"token":"test-token"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="mock-registry",scope="repository:owner/repo:pull"`, f.server.URL+"/token"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/owner/repo/manifests/" + f.manifestDigest:
			f.manifestGets.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			if f.manifestOverride != "" {
				_, _ = w.Write([]byte(f.manifestOverride))
			} else {
				_, _ = w.Write(f.manifest)
			}
		case "/v2/owner/repo/blobs/" + f.layerDigest:
			f.blobGets.Add(1)
			blob := f.layer
			if f.blobOverride != nil {
				blob = f.blobOverride
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(blob)))
			_, _ = w.Write(blob)
		default:
			http.NotFound(w, r)
		}
	}))
	manifest, err := json.Marshal(struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Config        struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int    `json:"size"`
		} `json:"config"`
		Layers []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int    `json:"size"`
		} `json:"layers"`
	}{SchemaVersion: 2, MediaType: "application/vnd.oci.image.manifest.v1+json", Config: struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int    `json:"size"`
	}{MediaType: "application/octet-stream", Digest: digest([]byte("config")), Size: 6}, Layers: []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int    `json:"size"`
	}{{MediaType: testLayerMediaType, Digest: f.layerDigest, Size: len(layer)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.manifest = manifest
	f.manifestDigest = digest(manifest)
	return f
}

func newTestManager(t *testing.T, f *registryFixture) (*Manager, string, string) {
	t.Helper()
	root := t.TempDir()
	lockPath := filepath.Join(root, "lock.json")
	stateDir, soundsPath := filepath.Join(root, "state"), filepath.Join(root, "sounds")
	lockBytes, err := json.Marshal(lock{Repository: strings.TrimPrefix(f.server.URL, "https://") + "/owner/repo", ManifestDigest: f.manifestDigest, LayerDigest: f.layerDigest, LayerSize: int64(len(f.layer))})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockBytes, 0600); err != nil {
		t.Fatal(err)
	}
	m, err := New(lockPath, stateDir, soundsPath)
	if err != nil {
		t.Fatal(err)
	}
	m.client = f.server.Client()
	return m, stateDir, soundsPath
}

func runAndStart(t *testing.T, m *Manager) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go m.Run(ctx)
	waitState(t, m, "missing")
	m.Start()
	return cancel
}

func waitState(t *testing.T, m *Manager, state string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m.Status().State == state {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for state %q; got %+v", state, m.Status())
}

func TestMockRegistryInstallRestartAndRepeatStart(t *testing.T) {
	layer := makeLayer(t, []tar.Header{{Name: "group", Typeflag: tar.TypeDir, Mode: 0750}, {Name: "group/hello.wav", Typeflag: tar.TypeReg, Mode: 0640, Size: 10}})
	f := newRegistry(t, layer)
	m, stateDir, sounds := newTestManager(t, f)
	cancel := runAndStart(t, m)
	waitState(t, m, "installed")
	cancel()
	if got, err := os.ReadFile(filepath.Join(sounds, "group", "hello.wav")); err != nil || string(got) != "sound-data" {
		t.Fatalf("installed file: %q, %v", got, err)
	}
	for _, p := range []string{sounds, filepath.Join(sounds, "group"), filepath.Join(sounds, "group", "hello.wav")} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0040 == 0 {
			t.Errorf("%s is not group-readable: %v", p, st.Mode())
		}
	}
	if st, err := os.Stat(filepath.Join(sounds, "group")); err != nil || st.Mode().Perm()&0010 == 0 {
		t.Errorf("group directory is not group-traversable: %v %v", st, err)
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	m2, _, _ := newTestManager(t, f)
	cancel2 := runAndStart(t, m2)
	waitState(t, m2, "installed")
	before := f.manifestGets.Load()
	m2.Start()
	time.Sleep(100 * time.Millisecond)
	if got := f.manifestGets.Load(); got != before {
		t.Fatalf("repeat Start downloaded again: manifests %d -> %d", before, got)
	}
	cancel2()
}

func TestMockRegistryRejectsUnsafeArchivesWithoutCorruption(t *testing.T) {
	cases := []struct {
		name   string
		header tar.Header
	}{
		{"traversal", tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0640, Size: 10}},
		{"symlink", tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "target"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRegistry(t, makeLayer(t, []tar.Header{tc.header}))
			m, _, sounds := newTestManager(t, f)
			if err := os.MkdirAll(sounds, 0755); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(sounds, "keep")
			if err := os.WriteFile(original, []byte("original"), 0644); err != nil {
				t.Fatal(err)
			}
			cancel := runAndStart(t, m)
			defer cancel()
			waitState(t, m, "error")
			if got, err := os.ReadFile(original); err != nil || string(got) != "original" {
				t.Fatalf("existing soundpack corrupted: %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(t.TempDir(), "escape")); !os.IsNotExist(err) {
				t.Fatalf("unexpected traversal output: %v", err)
			}
		})
	}
}

func TestMockRegistryRejectsWrongDigestsWithoutCorruption(t *testing.T) {
	for _, scenario := range []string{"blob", "manifest"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRegistry(t, makeLayer(t, []tar.Header{{Name: "ok", Typeflag: tar.TypeReg, Mode: 0640, Size: 10}}))
			if scenario == "blob" {
				f.blobOverride = []byte(strings.Repeat("x", len(f.layer)))
			} else {
				f.manifestOverride = `{"schemaVersion":2,"layers":[]}`
			}
			m, _, sounds := newTestManager(t, f)
			if err := os.MkdirAll(sounds, 0755); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(sounds, "keep")
			if err := os.WriteFile(original, []byte("original"), 0644); err != nil {
				t.Fatal(err)
			}
			cancel := runAndStart(t, m)
			defer cancel()
			waitState(t, m, "error")
			if got, err := os.ReadFile(original); err != nil || string(got) != "original" {
				t.Fatalf("existing soundpack corrupted: %q, %v", got, err)
			}
		})
	}
}

func TestAutomaticDeadlineSurvivesRebootAndOfflineDays(t *testing.T) {
	m := &Manager{stateDir: filepath.Join(t.TempDir(), "state")}
	now := time.Now()
	for _, tc := range []struct{ offset, want time.Duration }{{0, time.Hour}, {20 * time.Minute, 40 * time.Minute}, {72 * time.Hour, 0}} {
		wait, err := m.deadline(now.Add(tc.offset))
		if err != nil || wait != tc.want {
			t.Fatalf("after %v: delay=%v, err=%v", tc.offset, wait, err)
		}
	}
}

// Exercise the exact release archive without contacting GHCR. This can run in
// a read-only mount namespace with only TMPDIR writable.
func TestLocalOCICatalog(t *testing.T) {
	dir := os.Getenv("NABOS_TEST_CATALOG_DIR")
	if dir == "" {
		t.Skip("set NABOS_TEST_CATALOG_DIR to a built OCI package")
	}
	raw, e := os.ReadFile(filepath.Join(dir, "lock.json"))
	if e != nil {
		t.Fatal(e)
	}
	var l lock
	if e = json.Unmarshal(raw, &l); e != nil {
		t.Fatal(e)
	}
	h := http.NewServeMux()
	h.HandleFunc("GET /v2/test/catalog/manifests/"+l.ManifestDigest, func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(dir, "manifest.json"))
	})
	h.HandleFunc("GET /v2/test/catalog/blobs/"+l.LayerDigest, func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, filepath.Join(dir, "layer.tar.gz")) })
	server := httptest.NewTLSServer(h)
	defer server.Close()
	root := t.TempDir()
	l.Repository = strings.TrimPrefix(server.URL, "https://") + "/test/catalog"
	raw, _ = json.Marshal(l)
	lp := filepath.Join(root, "lock.json")
	if e = os.WriteFile(lp, raw, 0600); e != nil {
		t.Fatal(e)
	}
	m, e := New(lp, filepath.Join(root, "state"), filepath.Join(root, "managed-sounds"))
	if e != nil {
		t.Fatal(e)
	}
	m.client = server.Client()
	if e = m.install(context.Background()); e != nil {
		t.Fatal(e)
	}
	if !m.installed() {
		t.Fatal("missing activation marker")
	}
	if _, e = os.Stat(filepath.Join(m.sounds, "fr_FR")); e != nil {
		t.Fatal(e)
	}
}
