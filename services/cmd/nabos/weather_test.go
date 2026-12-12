package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guilhem/nabos/services/internal/config"
)

func setWeatherPlace(t *testing.T, a *App, name string, latitude float64) {
	t.Helper()
	if _, err := a.store.Update(func(s *config.Settings) error {
		s.Weather.Location, s.Weather.Latitude = name, latitude
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWeatherScheduleWindows(t *testing.T) {
	c := config.Defaults().Clock
	var schedule weatherSchedule
	for _, tc := range []struct {
		hour, min       int
		today, tomorrow bool
	}{
		{7, 0, false, false},
		{7, 1, true, false},
		{7, 2, false, false},
		{7, 5, false, false},
		{21, 55, false, false},
		{21, 56, false, true},
		{21, 59, false, false},
		{22, 0, false, false},
	} {
		now := time.Date(2026, 9, 28, tc.hour, tc.min, 0, 0, time.UTC)
		today, tomorrow := schedule.due(now, c, 3)
		if today != tc.today || tomorrow != tc.tomorrow {
			t.Errorf("%v: today=%t tomorrow=%t", now, today, tomorrow)
		}
	}
}

func TestWeatherSchedulePeriodic(t *testing.T) {
	var schedule weatherSchedule
	c := config.Defaults().Clock
	now := time.Date(2026, 9, 28, 17, 0, 0, 0, time.UTC)
	if today, tomorrow := schedule.due(now, c, 1); today || tomorrow {
		t.Fatal("first tick should schedule, not play")
	}
	if today, tomorrow := schedule.due(now.Add(2*time.Hour), c, 1); today || !tomorrow {
		t.Fatal("due evening forecast should be for tomorrow")
	}
	schedule.due(now.Add(3*time.Hour), c, 0)
	if today, tomorrow := schedule.due(now.Add(5*time.Hour), c, 1); today || tomorrow {
		t.Fatal("disabling announcements must discard the previous deadline")
	}
}

func TestForecastFallbackIsLocal(t *testing.T) {
	a := testApp(t)
	startNative(t, a)
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"daily":{"weather_code":[1,2],"temperature_2m_max":[20,21]}}`)
	}))
	defer server.Close()
	a.wx.ForecastURL = server.URL
	setWeatherPlace(t, a, "Paris", 48.86)
	a.refreshWeather(a.ctx)
	first := a.forecast
	if first == nil {
		t.Fatal(a.wxErr)
	}
	offline.Store(true)
	a.refreshWeather(a.ctx)
	if a.forecast != first || a.wxErr == "" {
		t.Fatal("lost the recent forecast during a brief outage")
	}
	setWeatherPlace(t, a, "Lyon", 45.75)
	a.refreshWeather(a.ctx)
	if a.forecast != nil || a.wxErr == "" {
		t.Fatal("kept the Paris forecast after a failed request for Lyon")
	}
}

func TestForecastRejectsLateResponses(t *testing.T) {
	for _, next := range []string{"Lyon", "", "Paris"} {
		t.Run("then_"+next, func(t *testing.T) {
			a := testApp(t)
			startNative(t, a)
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				temp := 25
				if calls.Add(1) == 1 {
					close(started)
					<-release
					temp = 10
				}
				fmt.Fprintf(w, `{"daily":{"weather_code":[1,2],"temperature_2m_max":[%d,21]}}`, temp)
			}))
			defer server.Close()
			a.wx.ForecastURL = server.URL
			setWeatherPlace(t, a, "Paris", 48.86)
			go func() { defer close(done); a.refreshWeather(a.ctx) }()
			defer func() {
				close(release)
				<-done
				if next == "" {
					if a.forecast != nil {
						t.Error("late response revived a cleared location")
					}
				} else if a.forecast == nil || a.forecast.MaxTemps[0] != 25 {
					t.Error("late response replaced the newer forecast")
				}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("first fetch did not start")
			}
			if next != "Paris" {
				setWeatherPlace(t, a, next, 45.75)
			}
			a.refreshWeather(a.ctx)
		})
	}
}
