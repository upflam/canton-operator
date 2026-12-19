// Package docker implements rollout.Engine on top of internal/dockerx.
package docker

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/upflam/canton-node-operator/internal/dockerx"
	"github.com/upflam/canton-node-operator/internal/rollout"
)

// dockerClient is the subset of *dockerx.Client the engine uses (faked in tests).
type dockerClient interface {
	Discover(managed map[string]bool) ([]dockerx.Container, error)
	EnsureAutoTag(cont dockerx.Container) (string, error)
	FindContainerEnv(key string) (string, bool)
	ImageExists(ref string) bool
	ImageID(ref string) string
	Pull(repo, ver, digest string) error
	Retag(repo, ver string) error
	Recreate(cont dockerx.Container, image string) (string, error)
	WaitHealthy(containerID string, timeout time.Duration) error
	Statuses(managed map[string]bool) ([]dockerx.Status, error)
}

type Engine struct {
	client dockerClient
	// mu guards verifiedAt: the poll loop and Slack approvals can run concurrently.
	mu         sync.Mutex
	verifiedAt map[string]verified // container name → last confirmed version and image

	statePath string     // verifiedAt is persisted here; "" disables persistence
	saveMu    sync.Mutex // serializes writes to statePath
}

// New connects to the Docker daemon; an empty statePath keeps the cache in memory.
func New(statePath string) (*Engine, error) {
	c, err := dockerx.New()
	if err != nil {
		return nil, err
	}
	return &Engine{client: c, verifiedAt: loadVerified(statePath), statePath: statePath}, nil
}

func (e *Engine) Kind() string { return "docker" }

func (e *Engine) Statuses(components map[string]bool) ([]rollout.ContainerStatus, error) {
	ss, err := e.client.Statuses(components)
	if err != nil {
		return nil, err
	}
	out := make([]rollout.ContainerStatus, 0, len(ss))
	for _, s := range ss {
		out = append(out, rollout.ContainerStatus{
			ID:           s.ID,
			Name:         s.Name,
			Component:    s.Component,
			Healthy:      s.Healthy,
			Stopped:      s.Stopped,
			Detail:       s.Detail,
			RestartCount: s.RestartCount,
		})
	}
	return out, nil
}

func (e *Engine) FindContainerEnv(key string) (string, bool) {
	return e.client.FindContainerEnv(key)
}

// Managed returns matching running workloads, ensuring each has an :auto tag.
func (e *Engine) Managed(components map[string]bool) ([]rollout.Workload, error) {
	containers, err := e.client.Discover(components)
	if err != nil {
		return nil, fmt.Errorf("discover: %w", err)
	}

	out := make([]rollout.Workload, 0, len(containers))
	for _, c := range containers {
		if _, err := e.client.EnsureAutoTag(c); err != nil {
			slog.Warn("ensure :auto tag failed",
				slog.String("container", c.Name),
				slog.Any("err", err),
			)
		}
		out = append(out, rollout.Workload{
			Name:      c.Name,
			Component: dockerx.ShortImageName(c.Image),
			Stack:     c.Project,
			Handle:    c,
		})
	}
	return out, nil
}

func (e *Engine) NeedsUpdate(w rollout.Workload, t rollout.Target) (bool, error) {
	c, ok := w.Handle.(dockerx.Container)
	if !ok {
		return false, fmt.Errorf("NeedsUpdate: unexpected Handle type %T", w.Handle)
	}
	repo := dockerx.RepoNoTag(c.Image)
	targetRef := repo + ":" + t.Version
	if e.client.ImageExists(targetRef) {
		// Compare per-container: the shared :auto tag may already have moved.
		targetID := e.client.ImageID(targetRef)
		upToDate := targetID != "" && c.RunningImageID == targetID
		// Record every verdict so the tag-absent fallback below still holds.
		if upToDate {
			e.setVerified(c.Name, verified{Version: t.Version, ImageID: targetID})
		} else {
			e.clearVerified(c.Name)
		}
		return !upToDate, nil
	}
	// Tag gone: trust the cache only if the container still runs the confirmed image.
	e.mu.Lock()
	v := e.verifiedAt[c.Name]
	e.mu.Unlock()
	return v.Version != t.Version || v.ImageID == "" || v.ImageID != c.RunningImageID, nil
}

// Prepare pulls everything before moving any :auto tag.
func (e *Engine) Prepare(ws []rollout.Workload, t rollout.Target) error {
	var repos []string
	seen := map[string]bool{}
	for _, w := range ws {
		c, ok := w.Handle.(dockerx.Container)
		if !ok {
			return fmt.Errorf("Prepare: unexpected Handle type %T", w.Handle)
		}
		if repo := dockerx.RepoNoTag(c.Image); !seen[repo] {
			seen[repo] = true
			repos = append(repos, repo)
		}
	}
	for _, repo := range repos {
		if err := e.client.Pull(repo, t.Version, t.Digest); err != nil {
			return err
		}
	}
	for _, repo := range repos {
		if err := e.client.Retag(repo, t.Version); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) Apply(w rollout.Workload, t rollout.Target) (bool, error) {
	c, ok := w.Handle.(dockerx.Container)
	if !ok {
		return false, fmt.Errorf("Apply: unexpected Handle type %T", w.Handle)
	}
	repo := dockerx.RepoNoTag(c.Image)
	targetRef := repo + ":" + t.Version
	runningID := c.RunningImageID

	targetID := e.client.ImageID(targetRef)

	// Already running the target content (tag was just missing locally).
	if runningID != "" && runningID == targetID {
		e.setVerified(c.Name, verified{Version: t.Version, ImageID: targetID})
		return false, nil
	}

	newID, err := e.client.Recreate(c, repo+":auto")
	if err != nil {
		return false, err
	}
	// Record before WaitHealthy; an unhealthy container is the health watch's job.
	e.setVerified(c.Name, verified{Version: t.Version, ImageID: targetID})
	return true, e.client.WaitHealthy(newID, 2*time.Minute)
}

func (e *Engine) setVerified(name string, v verified) {
	e.mu.Lock()
	if e.verifiedAt[name] == v {
		e.mu.Unlock()
		return
	}
	e.verifiedAt[name] = v
	snapshot := e.snapshotLocked()
	e.mu.Unlock()
	e.persist(snapshot)
}

// clearVerified drops a stale confirmation once the container leaves the target.
func (e *Engine) clearVerified(name string) {
	e.mu.Lock()
	if _, ok := e.verifiedAt[name]; !ok {
		e.mu.Unlock()
		return
	}
	delete(e.verifiedAt, name)
	snapshot := e.snapshotLocked()
	e.mu.Unlock()
	e.persist(snapshot)
}

func (e *Engine) snapshotLocked() map[string]verified {
	out := make(map[string]verified, len(e.verifiedAt))
	for k, v := range e.verifiedAt {
		out[k] = v
	}
	return out
}

func (e *Engine) persist(snapshot map[string]verified) {
	if e.statePath == "" {
		return
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if err := saveVerified(e.statePath, snapshot); err != nil {
		slog.Warn("persist confirmed-version cache failed",
			slog.String("path", e.statePath), slog.Any("err", err))
	}
}
