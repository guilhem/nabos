package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/guilhem/nabos/services/internal/clock"
	"github.com/guilhem/nabos/services/internal/config"
	"github.com/guilhem/nabos/services/internal/rabbit"
	"github.com/guilhem/nabos/services/internal/weather"
)

// Only the clock loop advances the schedule. Playback happens outside this state machine.
type weatherSchedule struct {
	next                    time.Time
	wakeupDone, bedtimeDone bool
}

func (s *weatherSchedule) due(now time.Time, c config.Clock, frequency int) (today, tomorrow bool) {
	switch frequency {
	case 1, 2:
		if s.next.IsZero() || now.After(s.next) {
			due := !s.next.IsZero()
			s.next = weather.NextAnnouncement(frequency, now, rand.IntN)
			return due && now.Hour() <= 18, due && now.Hour() > 18
		}
	case 3:
		s.next = time.Time{}
		w, b := clock.Schedule(c, now)
		at := func(h config.HM) time.Time {
			return time.Date(now.Year(), now.Month(), now.Day(), h.Hour, h.Min, 0, 0, now.Location())
		}
		wake, bed := at(w), at(b)
		morning := now.After(wake) && now.Before(wake.Add(5*time.Minute))
		evening := now.After(bed.Add(-5*time.Minute)) && now.Before(bed)
		today, tomorrow = morning && !s.wakeupDone, evening && !s.bedtimeDone
		s.wakeupDone, s.bedtimeDone = morning, evening
	default:
		s.next = time.Time{}
	}
	return today, tomorrow
}

// Clock

func (a *App) chime(hour int) {
	a.send(rabbit.Command{Action: rabbit.Message, Cancelable: true,
		Signature: &rabbit.Item{Audio: []string{"clock/signature.mp3"}},
		Body:      []rabbit.Item{{Audio: []string{fmt.Sprintf("clock/%d/*.mp3", hour)}}},
	})
}

var errClockUntrusted = errors.New("l'heure du lapin n'est pas fiable : connectez-le à Internet ou réglez l'heure dans Réglages")

// sayTime announces the nearest hour, only when the clock is exact.
func (a *App) sayTime() error {
	q, _, now := a.clockSnapshot()
	if q != clock.Exact {
		return errClockUntrusted
	}
	now = now.In(a.location())
	h := now.Hour()
	if now.Minute() >= 55 {
		h = (h + 1) % 24
	}
	a.chime(h)
	return nil
}

func (a *App) clockLoop(ctx context.Context) {
	for {
		wait := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-a.clockKick:
		}
		a.clockTick()
	}
}

func (a *App) clockTick() {
	q, _, now := a.clockSnapshot()
	if q != clock.Unknown {
		now = now.In(a.location())
	}
	st := a.store.Get()
	a.mu.Lock()
	act := clock.Decide(st.Clock, now, &a.clk, q)
	if act.Sleep || act.Wakeup {
		a.clk.Asleep = nil // wait for the core state
	}
	a.mu.Unlock()
	if act.ClearOverride {
		a.store.Update(func(s *config.Settings) error { s.Clock.Override = nil; return nil })
	}
	sounds := st.Clock.SleepSounds && time.Since(a.started) > time.Minute
	if act.Sleep {
		a.stopRadio()
		go func() {
			ctx, cancel := context.WithCancel(a.ctx)
			defer cancel()
			if a.acquireMedia(ctx) != nil {
				return
			}
			defer a.mediaGate.release()
			// The schedule may have changed while an interactive book finished.
			current := a.store.Get().Clock
			var should bool
			if current.Override != nil {
				should = *current.Override
			} else {
				quality, _, now := a.clockSnapshot()
				should = quality != clock.Unknown && clock.ShouldSleep(current, now.In(a.location()))
			}
			if !should {
				a.mu.Lock()
				awake := false
				a.clk.Asleep = &awake
				a.mu.Unlock()
				kick(a.clockKick)
				return
			}
			if sounds {
				c, stop := context.WithTimeout(ctx, time.Minute)
				a.playOwned(c, sequence("sleep/*.mp3", ""))
				stop()
			}
			a.send(rabbit.Command{Action: rabbit.Sleep})
		}()
	}
	if act.Wakeup {
		a.send(rabbit.Command{Action: rabbit.Wakeup})
		if sounds {
			a.send(rabbit.Command{Action: rabbit.Play, Cancelable: true, Sequence: []rabbit.Item{{Audio: []string{"wakeup/*.mp3"}}}})
		}
	}
	if act.Chime {
		a.chime(now.Hour())
	}
	if q != clock.Unknown {
		today, tomorrow := a.announcements.due(now, st.Clock, st.Weather.Frequency)
		if today {
			go a.announceWeather(0)
		}
		if tomorrow {
			go a.announceWeather(1)
		}
	}
}
