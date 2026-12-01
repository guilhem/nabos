package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"time"
)

func systemJournalHandler() http.HandlerFunc {
	active := make(chan struct{}, 1)
	return func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
		args := []string{"--reverse", "--no-pager", "--all"}
		if r.URL.Query().Get("format") == "jsonl" {
			args = append(args, "--quiet", "--output=json")
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Content-Disposition", `attachment; filename="nabos-journal.jsonl"`)
		} else {
			args = append(args, "--output=short-iso-precise")
		}
		if r.Method == http.MethodHead {
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			w.Header().Del("Content-Disposition")
			http.Error(w, "Lecture du journal déjà en cours. Réessayez dans un instant.", http.StatusServiceUnavailable)
			return
		}

		deadline := time.Now().Add(5 * time.Minute)
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
		cmd := exec.CommandContext(ctx, "journalctl", args...)
		pipe, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err == nil {
			n, copyErr := io.Copy(w, pipe)
			if copyErr != nil {
				cancel()
			}
			err = cmd.Wait()
			if copyErr != nil || err != nil && n > 0 {
				// An interrupted download must never look like a complete journal.
				panic(http.ErrAbortHandler)
			}
		}
		if err != nil {
			slog.Error("read system journal", "err", err)
			w.Header().Del("Content-Disposition")
			http.Error(w, "Le journal système est indisponible.", http.StatusServiceUnavailable)
		}
	}
}
