// Package rollout defines the container-runtime abstraction used by the agent.
package rollout

// Workload is a running instance managed by an Engine.
type Workload struct {
	Name      string
	Component string // short image name, e.g. "canton-participant"
	Stack     string // compose project; empty outside compose
	Handle    any    // engine-private
}

// ContainerStatus is a health snapshot of a managed workload for the health-watch loop.
type ContainerStatus struct {
	ID           string
	Name         string
	Component    string
	Healthy      bool
	Stopped      bool   // stopped on purpose; neither healthy nor down
	Detail       string // when not healthy: the reason (e.g. "restarting", "unhealthy")
	RestartCount int
}

type Target struct {
	Version string
	Digest  string
}

type Engine interface {
	Managed(components map[string]bool) ([]Workload, error)
	NeedsUpdate(w Workload, t Target) (bool, error)
	// Prepare stages t for every workload before any is recreated.
	Prepare(ws []Workload, t Target) error
	// Apply recreates w on the staged image and reports whether it did.
	Apply(w Workload, t Target) (bool, error)
	Kind() string
}
