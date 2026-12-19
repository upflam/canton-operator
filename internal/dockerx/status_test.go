package dockerx

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func TestStatusOf(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	inspect := func(state container.State, restarts int, policy container.RestartPolicyMode) container.InspectResponse {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
			ID: "id", Name: "/p-1", State: &state, RestartCount: restarts,
			HostConfig: &container.HostConfig{RestartPolicy: container.RestartPolicy{Name: policy}},
		}}
	}
	health := func(s string) *container.Health { return &container.Health{Status: s} }

	cases := []struct {
		name        string
		insp        container.InspectResponse
		wantHealthy bool
		wantStopped bool
	}{
		{"running", inspect(container.State{Status: "running", Running: true, StartedAt: ago(time.Hour)}, 0, container.RestartPolicyUnlessStopped), true, false},
		{"health starting", inspect(container.State{Status: "running", Running: true, StartedAt: ago(10 * time.Second), Health: health("starting")}, 0, ""), true, false},
		{"unhealthy", inspect(container.State{Status: "running", Running: true, StartedAt: ago(time.Hour), Health: health("unhealthy")}, 0, ""), false, false},
		{"restarting", inspect(container.State{Status: "restarting", Restarting: true}, 3, container.RestartPolicyUnlessStopped), false, false},
		{"up between crashes", inspect(container.State{Status: "running", Running: true, StartedAt: ago(10 * time.Second)}, 7, container.RestartPolicyUnlessStopped), false, false},
		{"stable after a past restart", inspect(container.State{Status: "running", Running: true, StartedAt: ago(10 * time.Minute)}, 1, container.RestartPolicyUnlessStopped), true, false},
		{"exited under on-failure", inspect(container.State{Status: "exited", ExitCode: 1}, 5, container.RestartPolicyOnFailure), false, false},
		{"stopped by hand", inspect(container.State{Status: "exited", ExitCode: 143}, 0, container.RestartPolicyUnlessStopped), false, true},
		{"dead", inspect(container.State{Status: "dead"}, 0, container.RestartPolicyAlways), false, false},
		{"created, start failed", inspect(container.State{Status: "created"}, 0, container.RestartPolicyUnlessStopped), false, false},
	}
	for _, c := range cases {
		got := statusOf(c.insp, "canton-participant", now)
		if got.Healthy != c.wantHealthy || got.Stopped != c.wantStopped {
			t.Errorf("%s: healthy=%v stopped=%v, want healthy=%v stopped=%v (detail %q)",
				c.name, got.Healthy, got.Stopped, c.wantHealthy, c.wantStopped, got.Detail)
		}
		if got.Name != "p-1" {
			t.Errorf("%s: name = %q, want p-1", c.name, got.Name)
		}
	}
}
