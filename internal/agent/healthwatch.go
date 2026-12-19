package agent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/upflam/canton-node-operator/internal/notify"
	"github.com/upflam/canton-node-operator/internal/rollout"
)

// statusReporter is optional; an engine without it skips the health watch.
type statusReporter interface {
	Statuses(components map[string]bool) ([]rollout.ContainerStatus, error)
}

type downInfo struct {
	component string
	firstDown time.Time
	lastAlert time.Time
	upSince   time.Time // zero while down; set on the first healthy check after
	// reportable: seen down or alerted on, so a one-off inspect miss gets no RECOVERED.
	reportable bool
}

type seenInfo struct {
	id        string
	component string
	restarts  int
}

type watchState struct {
	down map[string]*downInfo
	seen map[string]seenInfo // every container seen, so one that disappears is noticed
}

func newWatchState() *watchState {
	return &watchState{down: map[string]*downInfo{}, seen: map[string]seenInfo{}}
}

// forgetMissingAfter drops a container that stays gone, e.g. a stack removed for good.
const forgetMissingAfter = 24 * time.Hour

// recoverAfter keeps a container that crashes every few minutes from flapping to RECOVERED.
const recoverAfter = 10 * time.Minute

// reAlertInterval widens the reminder cadence the longer a container has been down.
func reAlertInterval(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < 30*time.Minute:
		return 10 * time.Minute
	case elapsed < 2*time.Hour:
		return 30 * time.Minute
	default:
		return time.Hour
	}
}

func healthWatch(ctx context.Context, sr statusReporter, n *notify.Notifier, components map[string]bool, check time.Duration, now func() time.Time) {
	w := newWatchState()
	t := time.NewTicker(check)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			checkHealthOnce(sr, n, components, w, now())
		}
	}
}

func checkHealthOnce(sr statusReporter, n *notify.Notifier, components map[string]bool, w *watchState, now time.Time) {
	statuses, err := sr.Statuses(components)
	if err != nil {
		slog.Warn("health-watch: status query failed", slog.Any("err", err))
		return
	}
	present := map[string]bool{}
	for _, s := range statuses {
		present[s.Name] = true
		prev, wasSeen := w.seen[s.Name]
		w.seen[s.Name] = seenInfo{id: s.ID, component: s.Component, restarts: s.RestartCount}
		if s.Stopped {
			if _, ok := w.down[s.Name]; ok {
				slog.Info(fmt.Sprintf("health-watch: %s stopped on purpose — no longer alerting", s.Name))
				delete(w.down, s.Name)
			}
			continue
		}
		healthy, detail := s.Healthy, s.Detail
		// A crash loop can look healthy at every check; a rising restart count gives it away.
		if healthy && wasSeen && prev.id == s.ID && s.RestartCount > prev.restarts {
			healthy, detail = false, fmt.Sprintf("restarted %d time(s) since the last check", s.RestartCount-prev.restarts)
		}
		if healthy {
			info, ok := w.down[s.Name]
			if !ok {
				continue
			}
			if info.upSince.IsZero() {
				info.upSince = now
			}
			if !info.reportable || now.Sub(info.upSince) >= recoverAfter {
				if info.reportable {
					n.Notify("%s (%s) RECOVERED after %s", info.component, s.Name, info.upSince.Sub(info.firstDown).Round(time.Minute))
				}
				delete(w.down, s.Name)
			}
			continue
		}
		w.markDown(n, s.Name, s.Component, detail, true, now)
	}

	// Gone: removed, or Recreate removed it and failed to create the replacement.
	for name, prev := range w.seen {
		if present[name] {
			continue
		}
		if info, ok := w.down[name]; ok && now.Sub(info.firstDown) >= forgetMissingAfter {
			n.Notify("%s (%s) missing for %s — no longer tracked", prev.component, name, now.Sub(info.firstDown).Round(time.Hour))
			delete(w.down, name)
			delete(w.seen, name)
			continue
		}
		w.markDown(n, name, prev.component, "container not found", false, now)
	}
}

// markDown stays quiet on first sighting; the update summary already reported it.
func (w *watchState) markDown(n *notify.Notifier, name, component, detail string, seenDown bool, now time.Time) {
	info, ok := w.down[name]
	if !ok {
		w.down[name] = &downInfo{component: component, firstDown: now, lastAlert: now, reportable: seenDown}
		return
	}
	info.reportable = info.reportable || seenDown
	info.upSince = time.Time{}
	elapsed := now.Sub(info.firstDown)
	if now.Sub(info.lastAlert) >= reAlertInterval(elapsed) {
		n.Alert("%s (%s) STILL DOWN for %s (%s) — please investigate", component, name, elapsed.Round(time.Minute), detail)
		info.lastAlert = now
		info.reportable = true
	}
}

func allComponents(groups []Group) map[string]bool {
	out := map[string]bool{}
	for _, g := range groups {
		for c := range g.Components {
			out[c] = true
		}
	}
	return out
}
