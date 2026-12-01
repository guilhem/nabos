package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type busyJournalClient struct {
	*httptest.ResponseRecorder
	started chan struct{}
	resume  chan struct{}
}

func (w *busyJournalClient) Write(p []byte) (int, error) {
	close(w.started)
	<-w.resume
	return w.ResponseRecorder.Write(p)
}

func installJournalFixture(t *testing.T, body string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte("#!"+sh+"\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestSystemJournal(t *testing.T) {
	t.Run("full journal in plain text", func(t *testing.T) {
		installJournalFixture(t, `printf '%s\n' "$@" 'kernel: old boot' 'NetworkManager: current boot' '<script>x</script>'`)
		w := httptest.NewRecorder()
		systemJournalHandler()(w, httptest.NewRequest(http.MethodGet, "/logs?unit=bogus&lines=1", nil))
		want := "--reverse\n--no-pager\n--all\n--output=short-iso-precise\nkernel: old boot\nNetworkManager: current boot\n<script>x</script>\n"
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("journal status %d, body %q", w.Code, w.Body)
		}
		if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			!strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") ||
			!strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal(w.Header())
		}
	})
	t.Run("structured download", func(t *testing.T) {
		installJournalFixture(t, `printf '%s\n' "$@"`)
		w := httptest.NewRecorder()
		systemJournalHandler()(w, httptest.NewRequest(http.MethodGet, "/logs?format=jsonl", nil))
		if w.Body.String() != "--reverse\n--no-pager\n--all\n--quiet\n--output=json\n" ||
			w.Header().Get("Content-Type") != "application/x-ndjson" ||
			w.Header().Get("Content-Disposition") != `attachment; filename="nabos-journal.jsonl"` {
			t.Fatalf("journal headers %v, output %q", w.Header(), w.Body)
		}
	})
	t.Run("reader unavailable", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		w := httptest.NewRecorder()
		systemJournalHandler()(w, httptest.NewRequest(http.MethodGet, "/logs?format=jsonl", nil))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Disposition") != "" {
			t.Fatal(w.Code)
		}
	})
	t.Run("reader failed after output", func(t *testing.T) {
		installJournalFixture(t, "printf 'partial journal'; exit 1")
		defer func() {
			if got := recover(); got != http.ErrAbortHandler {
				t.Fatalf("expected transport abort, got %v", got)
			}
		}()
		systemJournalHandler()(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/logs", nil))
	})
	t.Run("one reader for both formats", func(t *testing.T) {
		installJournalFixture(t, "printf 'journal'")
		journal := systemJournalHandler()
		w := &busyJournalClient{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
		done := make(chan struct{})
		go func() {
			defer close(done)
			journal(w, httptest.NewRequest(http.MethodGet, "/logs", nil))
		}()
		select {
		case <-w.started:
		case <-done:
			t.Fatal("journal did not stream to the first client")
		}
		next := httptest.NewRecorder()
		journal(next, httptest.NewRequest(http.MethodGet, "/logs?format=jsonl", nil))
		close(w.resume)
		<-done
		if next.Code != http.StatusServiceUnavailable || next.Header().Get("Content-Disposition") != "" {
			t.Fatalf("concurrent read returned %d, %v", next.Code, next.Header())
		}
		final := httptest.NewRecorder()
		journal(final, httptest.NewRequest(http.MethodGet, "/logs", nil))
		if final.Code != 200 || final.Body.String() != "journal" {
			t.Fatalf("next read returned %d, %q", final.Code, final.Body)
		}
	})
}
