// Package soundpack installs the image's pinned OCI sound catalog on persistent storage.
package soundpack

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

const (
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	layerType    = "application/vnd.oci.image.layer.v1.tar+gzip"
	marker       = ".soundpack-installed"
	maxLayer     = 512 << 20
	maxExpanded  = 768 << 20
)

var pinned = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type lock struct {
	Repository     string `json:"repository"`
	ManifestDigest string `json:"manifestDigest"`
	LayerDigest    string `json:"layerDigest"`
	LayerSize      int64  `json:"layerSize"`
}
type Status struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}
type Manager struct {
	lock             lock
	stateDir, sounds string
	mu               sync.Mutex
	status           Status
	start            chan struct{}
	client           *http.Client
}

func New(lockPath, stateDir, soundsPath string) (*Manager, error) {
	b, e := os.ReadFile(lockPath)
	if e != nil {
		return nil, e
	}
	var l lock
	if e = json.Unmarshal(b, &l); e != nil {
		return nil, e
	}
	r, e := remote.NewRepository(l.Repository)
	if e != nil || r.Reference.Reference != "" || !pinned.MatchString(l.ManifestDigest) || !pinned.MatchString(l.LayerDigest) || l.LayerSize <= 0 || l.LayerSize > maxLayer {
		return nil, errors.New("invalid sound catalog lock")
	}
	if !filepath.IsAbs(stateDir) || !filepath.IsAbs(soundsPath) || soundsPath == stateDir {
		return nil, errors.New("invalid sound catalog paths")
	}
	m := &Manager{lock: l, stateDir: stateDir, sounds: soundsPath, start: make(chan struct{}, 1), client: &http.Client{Timeout: 2 * time.Hour}, status: Status{State: "missing"}}
	if m.installed() {
		m.status.State = "installed"
	}
	return m, nil
}
func (m *Manager) installed() bool {
	b, e := os.ReadFile(filepath.Join(m.sounds, marker))
	return e == nil && strings.TrimSpace(string(b)) == m.lock.ManifestDigest
}
func (m *Manager) Status() Status { m.mu.Lock(); defer m.mu.Unlock(); return m.status }
func (m *Manager) set(state string, e error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = Status{State: state}
	if e != nil {
		m.status.Error = e.Error()
	}
}

// Start coalesces manual requests; Run owns the download and its lifetime.
func (m *Manager) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == "installed" || m.status.State == "downloading" {
		return
	}
	select {
	case m.start <- struct{}{}:
		m.status = Status{State: "downloading"}
	default:
	}
}

func (m *Manager) deadline(now time.Time) (time.Duration, error) {
	if err := os.MkdirAll(m.stateDir, 0700); err != nil {
		return 0, err
	}
	path := filepath.Join(m.stateDir, "first-run")
	b, e := os.ReadFile(path)
	if e == nil {
		var t time.Time
		if t.UnmarshalText(b) == nil && !t.After(now) {
			return max(0, t.Add(time.Hour).Sub(now)), nil
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return 0, e
	}
	b, _ = now.UTC().MarshalText()
	if err := os.WriteFile(path+".tmp", b, 0600); err != nil {
		return 0, err
	}
	return time.Hour, os.Rename(path+".tmp", path)
}
func (m *Manager) Run(ctx context.Context) {
	if m.installed() {
		// Power loss after an exchange can leave the old catalog here.
		_ = os.RemoveAll(m.stagingPath())
		m.set("installed", nil)
		return
	}
	delay, e := m.deadline(time.Now())
	if e != nil {
		m.set("error", e)
		delay = time.Hour
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	backoff := 5 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-m.start:
		}
		if ctx.Err() != nil {
			return
		}
		m.set("downloading", nil)
		err := m.install(ctx)
		if err == nil {
			m.set("installed", nil)
			return
		}
		m.set("error", err)
		timer.Reset(backoff)
		backoff = min(time.Hour, 2*backoff)
	}
}
func hash(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
func (m *Manager) install(ctx context.Context) error {
	if m.installed() {
		return nil
	}
	repo, err := remote.NewRepository(m.lock.Repository)
	if err != nil {
		return err
	}
	ac := &auth.Client{Client: m.client, Cache: auth.NewCache()}
	ctx = auth.AppendRepositoryScope(ctx, repo.Reference, auth.ActionPull)
	get := func(resource, digest, accept string) (io.ReadCloser, error) {
		u := "https://" + repo.Reference.Registry + "/v2/" + repo.Reference.Repository + "/" + resource + "/" + digest
		req, e := http.NewRequestWithContext(ctx, "GET", u, nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Accept", accept)
		req.Header.Set("Accept-Encoding", "identity")
		resp, e := ac.Do(req)
		if e != nil {
			return nil, fmt.Errorf("catalog registry request failed: %w", e)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("catalog registry %s: HTTP %d", resource, resp.StatusCode)
		}
		return resp.Body, nil
	}
	body, err := get("manifests", m.lock.ManifestDigest, manifestType)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(body, (1<<20)+1))
	body.Close()
	if err != nil {
		return err
	}
	if len(b) > 1<<20 || hash(b) != m.lock.ManifestDigest {
		return errors.New("catalog manifest digest mismatch")
	}
	var manifest struct {
		SchemaVersion int
		MediaType     string
		Layers        []struct {
			MediaType, Digest string
			Size              int64
		}
	}
	if json.Unmarshal(b, &manifest) != nil || manifest.SchemaVersion != 2 || manifest.MediaType != manifestType || len(manifest.Layers) != 1 {
		return errors.New("invalid catalog manifest")
	}
	d := manifest.Layers[0]
	if d.MediaType != layerType || d.Digest != m.lock.LayerDigest || d.Size != m.lock.LayerSize {
		return errors.New("catalog layer does not match image lock")
	}
	parent := filepath.Dir(m.sounds)
	if err = os.MkdirAll(parent, 0750); err != nil {
		return err
	}
	stage := m.stagingPath()
	if err = os.RemoveAll(stage); err != nil {
		return err
	}
	if err = os.Mkdir(stage, 0750); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	body, err = get("blobs", d.Digest, "application/octet-stream")
	if err != nil {
		return err
	}
	defer body.Close()
	lr := &io.LimitedReader{R: body, N: d.Size + 1}
	h := sha256.New()
	compressed := io.TeeReader(lr, h)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err = extract(ctx, gz, stage); err != nil {
		return err
	} // Read through the gzip trailer, and hash every compressed byte.
	if n, e := io.Copy(io.Discard, io.LimitReader(gz, 1<<20)); e != nil || n == 1<<20 {
		return errors.New("invalid catalog gzip trailer")
	}
	if _, err = io.Copy(io.Discard, compressed); err != nil {
		return err
	}
	if lr.N != 1 || fmt.Sprintf("sha256:%x", h.Sum(nil)) != d.Digest {
		return errors.New("catalog layer digest or length mismatch")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = os.WriteFile(filepath.Join(stage, marker), []byte(m.lock.ManifestDigest+"\n"), 0640); err != nil {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = unix.Syncfs(int(dir.Fd())); err != nil {
		return err
	}
	// Exchange complete directories in one operation. An interrupted update never
	// leaves a half-installed catalog and never modifies user uploads.
	if _, err = os.Lstat(m.sounds); errors.Is(err, os.ErrNotExist) {
		err = os.Rename(stage, m.sounds)
	} else if err == nil {
		if _, e := os.Stat(filepath.Join(m.sounds, marker)); e != nil {
			return errors.New("refusing to replace unmanaged sound directory")
		}
		err = unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, m.sounds, unix.RENAME_EXCHANGE)
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}
func extract(ctx context.Context, r io.Reader, stage string) error {
	tr := tar.NewReader(r)
	var total int64
	for count := 0; ; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h, e := tr.Next()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		name := strings.TrimSuffix(h.Name, "/")
		if count >= 50000 || !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." || name == marker || strings.Contains(name, "\\") {
			return errors.New("unsafe catalog archive entry")
		}
		dst := filepath.Join(stage, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if e = os.MkdirAll(dst, 0750); e != nil {
				return e
			}
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > maxExpanded-total {
				return errors.New("expanded catalog too large")
			}
			total += h.Size
			if e = os.MkdirAll(filepath.Dir(dst), 0750); e != nil {
				return e
			}
			var fs unix.Statfs_t
			if e = unix.Statfs(stage, &fs); e != nil {
				return e
			}
			if uint64(fs.Bavail)*uint64(fs.Bsize) < uint64(h.Size)+(32<<20) {
				return errors.New("insufficient persistent storage for catalog")
			}
			f, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
			if e != nil {
				return e
			}
			_, e = io.CopyN(f, tr, h.Size)
			ce := f.Close()
			if e != nil {
				return e
			}
			if ce != nil {
				return ce
			}
		default:
			return errors.New("unsupported catalog archive entry")
		}
	}
}

func (m *Manager) stagingPath() string {
	return filepath.Join(filepath.Dir(m.sounds), ".nabos-soundpack-staging")
}
