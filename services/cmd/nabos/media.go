package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/guilhem/nabos/services/internal/rabbit"
)

// A single reservation spans an entire playback, interaction or maintenance
// operation. Maintenance must never wait for the gate while holding agent.mu.
type mediaGate chan struct{}

func (g mediaGate) tryAcquire() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g mediaGate) release() { <-g }

func (a *App) acquireMedia(ctx context.Context) error {
	select {
	case a.mediaGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	a.agent.mu.Lock()
	blocked := a.agent.recovering || a.agent.held
	a.agent.mu.Unlock()
	// Both select cases may be ready, or the request may expire during recovery.
	if err := ctx.Err(); err != nil {
		a.mediaGate.release()
		return err
	}
	if blocked {
		a.mediaGate.release()
		return errors.New("maintenance en cours")
	}
	return nil
}

func (a *App) stopRadio() {
	a.mu.Lock()
	cancel := a.radioCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Results are not retained: a lost core cannot finish any of its old media.
func (a *App) stopMedia() {
	a.stopInteraction()
	a.stopRadio()
	a.mu.Lock()
	cancel := a.mediaCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// All media passes through this gate. Interactive sequences keep it between
// chapters, so a chime cannot slip between a book's cancellation and next page.
func (a *App) media(ctx context.Context, command rabbit.Command, wait time.Duration) error {
	a.stopRadio()
	queueCtx, cancel := context.WithTimeout(ctx, cmdTTL)
	err := a.acquireMedia(queueCtx)
	cancel()
	if err != nil {
		return err
	}
	defer a.mediaGate.release()
	ctx, cancel = context.WithTimeout(ctx, wait)
	defer cancel()
	return a.playOwned(ctx, command)
}

func (a *App) cancelMedia(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := a.rabbit.Do(ctx, rabbit.Command{Action: rabbit.Cancel, Target: id, Deadline: time.Now().Add(3 * time.Second)})
	if err == nil {
		err = result.Err()
	}
	if err != nil {
		slog.Debug("cancel command", "err", err)
	}
	return err
}

func (a *App) playOwned(ctx context.Context, command rabbit.Command) error {
	// Callers hold mediaGate, so this handle belongs to the only active play.
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.mediaCancel = cancel
	a.mu.Unlock()
	defer func() {
		cancel()
		a.mu.Lock()
		a.mediaCancel = nil
		a.mu.Unlock()
	}()
	command.ID, command.Deadline = rabbit.NewID(), time.Now().Add(cmdTTL)
	r, err := a.rabbit.Do(ctx, command)
	if err != nil {
		a.cancelMedia(command.ID)
		return err
	}
	return r.Err()
}
