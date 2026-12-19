package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/upflam/canton-node-operator/internal/notify"
	"github.com/upflam/canton-node-operator/internal/rollout"
)

type fakeStatus struct{ next []rollout.ContainerStatus }

func (f *fakeStatus) Statuses(map[string]bool) ([]rollout.ContainerStatus, error) {
	return f.next, nil
}

func countContaining(texts []string, sub string) int {
	n := 0
	for _, t := range texts {
		if strings.Contains(t, sub) {
			n++
		}
	}
	return n
}

func TestHealthWatch_ReAlertsAndRecovers(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	comps := map[string]bool{"canton-participant": true}
	w := newWatchState()

	unhealthy := []rollout.ContainerStatus{{Name: "p-1", Component: "canton-participant", Healthy: false, Detail: "restarting"}}
	healthy := []rollout.ContainerStatus{{Name: "p-1", Component: "canton-participant", Healthy: true}}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sr := &fakeStatus{}
	run := func(st []rollout.ContainerStatus, at time.Time) {
		sr.next = st
		checkHealthOnce(sr, n, comps, w, at)
	}

	run(unhealthy, base)                    // first sighting — no alert
	run(unhealthy, base.Add(5*time.Minute)) // 5m < 10m — no alert
	if got := countContaining(texts(), "STILL DOWN"); got != 0 {
		t.Fatalf("no re-alert expected within the first interval, got %d", got)
	}
	run(unhealthy, base.Add(10*time.Minute)) // 10m — alert #1
	run(unhealthy, base.Add(15*time.Minute)) // 5m since last — no alert
	run(unhealthy, base.Add(21*time.Minute)) // 11m since last, elapsed 21m (<30m → 10m) — alert #2
	run(healthy, base.Add(25*time.Minute))   // up, but not yet for recoverAfter
	if got := countContaining(texts(), "RECOVERED"); got != 0 {
		t.Fatalf("RECOVERED must wait until the container has stayed up, got %d", got)
	}
	run(healthy, base.Add(35*time.Minute)) // up for 10m — one notice

	got := texts()
	if n := countContaining(got, "STILL DOWN"); n != 2 {
		t.Fatalf("want 2 re-alerts, got %d: %v", n, got)
	}
	if n := countContaining(got, "RECOVERED"); n != 1 {
		t.Fatalf("want 1 recovery notice, got %d: %v", n, got)
	}
	if _, ok := w.down["p-1"]; ok {
		t.Fatal("recovered container must be cleared from the down set")
	}
}

// A crash loop reads "running" at every check; the restart count must keep it down.
func TestHealthWatch_CrashLoopStaysDown(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	w := newWatchState()
	sr := &fakeStatus{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for i := 0; i <= 12; i++ {
		sr.next = []rollout.ContainerStatus{{ID: "c1", Name: "p-1", Component: "canton-participant", Healthy: true, RestartCount: i}}
		checkHealthOnce(sr, n, nil, w, base.Add(time.Duration(i)*time.Minute))
	}
	got := texts()
	if c := countContaining(got, "RECOVERED"); c != 0 {
		t.Fatalf("a crash loop must not be reported RECOVERED: %v", got)
	}
	if c := countContaining(got, "STILL DOWN"); c != 1 {
		t.Fatalf("want one re-alert after 10m of restarts, got %d: %v", c, got)
	}

	// A recreate gives a new container ID with a fresh count; that alone is not a crash.
	sr.next = []rollout.ContainerStatus{{ID: "c2", Name: "p-1", Component: "canton-participant", Healthy: true}}
	checkHealthOnce(sr, n, nil, w, base.Add(13*time.Minute))
	checkHealthOnce(sr, n, nil, w, base.Add(23*time.Minute))
	if c := countContaining(texts(), "RECOVERED"); c != 1 {
		t.Fatalf("want RECOVERED once the replacement runs cleanly, got %v", texts())
	}
}

func TestHealthWatch_SparseCrashesStayDown(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	w := newWatchState()
	sr := &fakeStatus{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for m := 0; m <= 60; m++ {
		restarts := m/5 + 1
		sinceCrash := m % 5
		sr.next = []rollout.ContainerStatus{{
			ID: "c1", Name: "p-1", Component: "canton-participant", RestartCount: restarts,
			Healthy: sinceCrash >= 2, Detail: "crash-looping",
		}}
		checkHealthOnce(sr, n, nil, w, base.Add(time.Duration(m)*time.Minute))
	}
	got := texts()
	if c := countContaining(got, "RECOVERED"); c != 0 {
		t.Fatalf("a container crashing every 5m must not be reported RECOVERED: %v", got)
	}
	if c := countContaining(got, "STILL DOWN"); c < 2 {
		t.Fatalf("want STILL DOWN reminders, got %v", got)
	}
}

// A container that disappears is reported missing, never RECOVERED.
func TestHealthWatch_MissingIsNotRecovered(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	w := newWatchState()
	sr := &fakeStatus{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := rollout.ContainerStatus{ID: "c1", Name: "p-1", Component: "canton-participant"}

	sr.next = []rollout.ContainerStatus{{ID: p.ID, Name: p.Name, Component: p.Component, Detail: "unhealthy"}}
	checkHealthOnce(sr, n, nil, w, base)
	sr.next = nil // removed, or the recreate failed after removing it
	checkHealthOnce(sr, n, nil, w, base.Add(5*time.Minute))
	checkHealthOnce(sr, n, nil, w, base.Add(10*time.Minute))

	got := texts()
	if c := countContaining(got, "RECOVERED"); c != 0 {
		t.Fatalf("a vanished container must not be reported RECOVERED: %v", got)
	}
	if c := countContaining(got, "container not found"); c != 1 {
		t.Fatalf("want one missing re-alert, got %v", got)
	}

	checkHealthOnce(sr, n, nil, w, base.Add(25*time.Hour))
	if c := countContaining(texts(), "no longer tracked"); c != 1 {
		t.Fatalf("want the container dropped after a day missing, got %v", texts())
	}
}

// A one-off inspect miss on a healthy container stays silent.
func TestHealthWatch_BriefMissSilent(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	w := newWatchState()
	sr := &fakeStatus{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ok := []rollout.ContainerStatus{{ID: "c1", Name: "p-1", Component: "canton-participant", Healthy: true}}

	sr.next = ok
	checkHealthOnce(sr, n, nil, w, base)
	sr.next = nil
	checkHealthOnce(sr, n, nil, w, base.Add(time.Minute))
	sr.next = ok
	checkHealthOnce(sr, n, nil, w, base.Add(2*time.Minute))
	if got := texts(); len(got) != 0 {
		t.Fatalf("want no messages, got %v", got)
	}
}

// Stopping a container on purpose ends the alerts for it.
func TestHealthWatch_StoppedOnPurposeIsQuiet(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()
	n := notify.New(hook.URL)
	w := newWatchState()
	sr := &fakeStatus{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	sr.next = []rollout.ContainerStatus{{ID: "c1", Name: "w-1", Component: "wallet-web-ui", Detail: "unhealthy"}}
	checkHealthOnce(sr, n, nil, w, base)
	sr.next = []rollout.ContainerStatus{{ID: "c1", Name: "w-1", Component: "wallet-web-ui", Stopped: true, Detail: "stopped"}}
	for i := 1; i <= 6; i++ {
		checkHealthOnce(sr, n, nil, w, base.Add(time.Duration(i)*time.Hour))
	}
	if got := texts(); len(got) != 0 {
		t.Fatalf("want no alerts for a container stopped on purpose, got %v", got)
	}
}

func TestReAlertInterval_Escalates(t *testing.T) {
	cases := []struct {
		elapsed time.Duration
		want    time.Duration
	}{
		{5 * time.Minute, 10 * time.Minute},
		{29 * time.Minute, 10 * time.Minute},
		{31 * time.Minute, 30 * time.Minute},
		{90 * time.Minute, 30 * time.Minute},
		{3 * time.Hour, time.Hour},
	}
	for _, c := range cases {
		if got := reAlertInterval(c.elapsed); got != c.want {
			t.Errorf("reAlertInterval(%s) = %s, want %s", c.elapsed, got, c.want)
		}
	}
}
