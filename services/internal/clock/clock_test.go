package clock

import (
	"testing"
	"time"

	"github.com/guilhem/nabos/services/internal/config"
)

func at(day, h, m int) time.Time { return time.Date(2026, 9, day, h, m, 0, 0, time.UTC) } // 2026-09-28 is a Monday

func TestScheduleAndChime(t *testing.T) {
	c := config.Defaults().Clock // 7:00 - 22:00
	awake, asleep := false, true
	st := &State{Asleep: &awake, LastChime: -1}
	if a := Decide(c, at(28, 22, 0), st, Exact); !a.Sleep || a.Chime {
		t.Fatalf("22:00 should sleep without chime: %+v", a)
	}
	if a := Decide(c, at(28, 23, 0), st, Unknown); a != (Actions{}) {
		t.Fatal("unknown clock must do nothing")
	}
	st.Asleep = &asleep
	if a := Decide(c, at(29, 7, 0), st, Coarse); !a.Wakeup || a.Chime {
		t.Fatalf("coarse clock: wake up but never announce the time: %+v", a)
	}
	if a := Decide(c, at(29, 7, 0), st, Exact); !a.Wakeup || !a.Chime {
		t.Fatalf("7:00 wake up and chime: %+v", a)
	}
	st.Asleep = &awake
	if a := Decide(c, at(29, 7, 0), st, Exact); a.Chime {
		t.Fatal("chime twice in the same hour")
	}
	Decide(c, at(29, 7, 6), st, Exact)
	if a := Decide(c, at(29, 8, 0), st, Exact); !a.Chime || a.Sleep || a.Wakeup {
		t.Fatalf("8:00: %+v", a)
	}
}

func TestUnknownTimeOnlyAppliesManualOverrides(t *testing.T) {
	c := config.Defaults().Clock
	for _, sleep := range []bool{false, true} {
		current := !sleep
		st := &State{Asleep: &current, LastChime: -1}
		c.Override = &sleep
		for _, hour := range []int{8, 23} {
			if got := Decide(c, at(28, hour, 0), st, Unknown); got != (Actions{Sleep: sleep, Wakeup: !sleep}) {
				t.Errorf("override=%t: %+v", sleep, got)
			}
		}
	}
}

func TestScheduleUsesCivilBoundaryAcrossDST(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	c := config.Defaults().Clock
	c.PerDay = true
	c.Days[5].Wakeup.Hour = 9
	c.Days[6].Wakeup.Hour = 6
	for _, tc := range []struct {
		utc  string
		want int
	}{
		{"2026-03-29T00:59:00Z", 9}, // 01:59 CET
		{"2026-03-29T01:00:00Z", 6}, // 03:00 CEST
		{"2026-03-29T01:30:00Z", 6},
		{"2026-10-25T00:30:00Z", 9}, // first 02:30
		{"2026-10-25T01:30:00Z", 9}, // second 02:30
		{"2026-10-25T02:00:00Z", 6},
	} {
		instant, err := time.Parse(time.RFC3339, tc.utc)
		if err != nil {
			t.Fatal(err)
		}
		now := instant.In(paris)
		if w, _ := Schedule(c, now); w.Hour != tc.want {
			t.Errorf("%s: wake hour = %d, want %d", now, w.Hour, tc.want)
		}
	}
}

func TestOverrideAndOvernightSchedule(t *testing.T) {
	c := config.Defaults().Clock
	yes := true
	c.Override = &yes
	awake := false
	st := &State{Asleep: &awake, LastChime: -1}
	if a := Decide(c, at(28, 15, 0), st, Exact); !a.Sleep || a.Chime || a.ClearOverride {
		t.Fatalf("override to sleep at 15:00: %+v", a)
	}
	if a := Decide(c, at(28, 23, 0), st, Exact); !a.ClearOverride {
		t.Fatal("override must clear once the schedule agrees")
	}
	// Per-day: Monday bedtime 01:30 (Tuesday morning still uses Monday).
	c = config.Defaults().Clock
	c.PerDay = true
	c.Days[0] = config.Day{Wakeup: config.HM{Hour: 8}, Sleep: config.HM{Hour: 1, Min: 30}}
	if ShouldSleep(c, at(29, 1, 0)) {
		t.Fatal("01:00 on Tuesday uses Monday's 01:30 bedtime")
	}
	if !ShouldSleep(c, at(29, 1, 45)) {
		t.Fatal("01:45 should sleep")
	}
}
