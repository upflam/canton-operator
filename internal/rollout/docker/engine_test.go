package docker

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"testing"

	"github.com/upflam/canton-node-operator/internal/dockerx"
	"github.com/upflam/canton-node-operator/internal/rollout"
)

// fakeDocker simulates the Docker image store and records pulls and recreates.
type fakeDocker struct {
	images      map[string]string // ref -> image id
	pulled      []string          // repos pulled, in order
	pullErr     map[string]error  // repo -> pull error
	recreateErr error
	recreated   []string // container names recreated, in order
}

func (f *fakeDocker) ImageExists(ref string) bool { _, ok := f.images[ref]; return ok }
func (f *fakeDocker) ImageID(ref string) string   { return f.images[ref] }

func (f *fakeDocker) Pull(repo, ver, _ string) error {
	f.pulled = append(f.pulled, repo)
	if err := f.pullErr[repo]; err != nil {
		return err
	}
	f.images[repo+":"+ver] = "sha-" + ver
	return nil
}

func (f *fakeDocker) Retag(repo, ver string) error {
	f.images[repo+":auto"] = f.images[repo+":"+ver]
	return nil
}

func (f *fakeDocker) Recreate(cont dockerx.Container, _ string) (string, error) {
	if f.recreateErr != nil {
		return "", f.recreateErr
	}
	f.recreated = append(f.recreated, cont.Name)
	return "new-" + cont.Name, nil
}

func (f *fakeDocker) WaitHealthy(string, time.Duration) error               { return nil }
func (f *fakeDocker) Discover(map[string]bool) ([]dockerx.Container, error) { return nil, nil }
func (f *fakeDocker) EnsureAutoTag(dockerx.Container) (string, error)       { return "", nil }
func (f *fakeDocker) FindContainerEnv(string) (string, bool)                { return "", false }
func (f *fakeDocker) Statuses(map[string]bool) ([]dockerx.Status, error)    { return nil, nil }

// Two validators on one host share the same image and the same local :auto tag.
// Updating the first moves that shared tag to the target; the second must still be
// detected as needing the update and must still be recreated.
func TestTwoValidatorsOnOneHost_SecondNotSkipped(t *testing.T) {
	const (
		repo    = "ghcr.io/foo/validator-app"
		oldID   = "sha-0.10.1"
		version = "0.10.2"
	)
	f := &fakeDocker{images: map[string]string{repo + ":auto": oldID}}
	e := &Engine{client: f, verifiedAt: map[string]verified{}}

	mk := func(name string) rollout.Workload {
		c := dockerx.Container{ID: name, Name: name, Image: repo + ":auto", RunningImageID: oldID}
		return rollout.Workload{Name: name, Component: "validator-app", Handle: c}
	}
	first, second := mk("devnet-validator"), mk("testnet-validator")
	target := rollout.Target{Version: version}

	for _, w := range []rollout.Workload{first, second} {
		need, err := e.NeedsUpdate(w, target)
		if err != nil {
			t.Fatalf("%s: NeedsUpdate: %v", w.Name, err)
		}
		if !need {
			t.Fatalf("%s: want needsUpdate=true before any apply", w.Name)
		}
	}

	if err := e.Prepare([]rollout.Workload{first, second}, target); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if len(f.pulled) != 1 {
		t.Fatalf("a repo shared by two containers must be pulled once, got %v", f.pulled)
	}
	if _, err := e.Apply(first, target); err != nil {
		t.Fatalf("apply first: %v", err)
	}

	need, err := e.NeedsUpdate(second, target)
	if err != nil {
		t.Fatalf("NeedsUpdate second: %v", err)
	}
	if !need {
		t.Fatal("second validator skipped: NeedsUpdate=false after the shared :auto tag moved to the target")
	}

	if _, err := e.Apply(second, target); err != nil {
		t.Fatalf("apply second: %v", err)
	}
	if len(f.recreated) != 2 {
		t.Fatalf("want both validators recreated, got %v", f.recreated)
	}
}

func TestNeedsUpdate_NoFlapAfterVersionTagRemoved(t *testing.T) {
	const (
		repo    = "ghcr.io/foo/validator-app"
		id      = "sha-0.10.3"
		version = "0.10.3"
	)
	f := &fakeDocker{images: map[string]string{repo + ":auto": id, repo + ":" + version: id}}
	e := &Engine{client: f, verifiedAt: map[string]verified{}}

	mk := func(name string) rollout.Workload {
		c := dockerx.Container{ID: name, Name: name, Image: repo + ":auto", RunningImageID: id}
		return rollout.Workload{Name: name, Component: "validator-app", Handle: c}
	}
	pair := []rollout.Workload{mk("devnet-validator"), mk("testnet-validator")}
	target := rollout.Target{Version: version}

	// Both current while the :version tag is present; neither goes through Apply.
	for _, w := range pair {
		if need, _ := e.NeedsUpdate(w, target); need {
			t.Fatalf("%s: want needsUpdate=false while at target", w.Name)
		}
	}

	delete(f.images, repo+":"+version) // tag pruned / replaced

	for _, w := range pair {
		need, err := e.NeedsUpdate(w, target)
		if err != nil {
			t.Fatalf("%s: NeedsUpdate: %v", w.Name, err)
		}
		if need {
			t.Fatalf("%s: flipped to needsUpdate after :version tag removed", w.Name)
		}
	}
}

// The cache survives a restart, so containers already at the target don't re-alert.
func TestVerifiedCache_PersistsAcrossRestart(t *testing.T) {
	const (
		repo    = "ghcr.io/foo/validator-app"
		id      = "sha-0.10.3"
		version = "0.10.3"
	)
	path := filepath.Join(t.TempDir(), "verified.json")
	f := &fakeDocker{images: map[string]string{repo + ":auto": id, repo + ":" + version: id}}

	c := dockerx.Container{ID: "v", Name: "v", Image: repo + ":auto", RunningImageID: id}
	w := rollout.Workload{Name: "v", Component: "validator-app", Handle: c}
	target := rollout.Target{Version: version}

	e := &Engine{client: f, verifiedAt: loadVerified(path), statePath: path}
	if need, _ := e.NeedsUpdate(w, target); need {
		t.Fatal("want needsUpdate=false while at target")
	}

	// Restart with the :version tag gone.
	delete(f.images, repo+":"+version)
	restarted := &Engine{client: f, verifiedAt: loadVerified(path), statePath: path}
	if need, err := restarted.NeedsUpdate(w, target); err != nil || need {
		t.Fatalf("after restart want needsUpdate=false, got need=%v err=%v", need, err)
	}
}

// A container already running the target image is not recreated again.
func TestNeedsUpdate_AlreadyAtTargetIsNoop(t *testing.T) {
	const repo = "ghcr.io/foo/validator-app"
	f := &fakeDocker{images: map[string]string{
		repo + ":auto":   "sha-0.10.2",
		repo + ":0.10.2": "sha-0.10.2",
	}}
	e := &Engine{client: f, verifiedAt: map[string]verified{}}

	c := dockerx.Container{ID: "v", Name: "v", Image: repo + ":auto", RunningImageID: "sha-0.10.2"}
	w := rollout.Workload{Name: "v", Component: "validator-app", Handle: c}

	need, err := e.NeedsUpdate(w, rollout.Target{Version: "0.10.2"})
	if err != nil {
		t.Fatalf("NeedsUpdate: %v", err)
	}
	if need {
		t.Fatal("container already at target must not need an update")
	}
}

// A failed pull must leave every :auto tag untouched, including repos pulled before it.
func TestPrepare_FailedPullRetagsNothing(t *testing.T) {
	const (
		participant = "ghcr.io/foo/canton-participant"
		validator   = "ghcr.io/foo/validator-app"
	)
	f := &fakeDocker{
		images:  map[string]string{participant + ":auto": "sha-old", validator + ":auto": "sha-old"},
		pullErr: map[string]error{validator: errors.New("registry unavailable")},
	}
	e := &Engine{client: f, verifiedAt: map[string]verified{}}
	mk := func(name, repo string) rollout.Workload {
		return rollout.Workload{Name: name, Handle: dockerx.Container{Name: name, Image: repo + ":auto"}}
	}
	ws := []rollout.Workload{mk("participant", participant), mk("validator", validator)}

	if err := e.Prepare(ws, rollout.Target{Version: "0.11.0"}); err == nil {
		t.Fatal("want an error when a pull fails")
	}
	for _, repo := range []string{participant, validator} {
		if got := f.images[repo+":auto"]; got != "sha-old" {
			t.Fatalf("%s:auto moved to %s after a failed prepare", repo, got)
		}
	}
}

func TestNeedsUpdate_CacheRequiresRunningTargetImage(t *testing.T) {
	const (
		repo    = "ghcr.io/foo/canton-participant"
		oldID   = "sha-0.10.6"
		version = "0.11.0"
	)
	target := rollout.Target{Version: version}
	mk := func(running string) rollout.Workload {
		c := dockerx.Container{ID: "p", Name: "p", Image: repo + ":auto", RunningImageID: running}
		return rollout.Workload{Name: "p", Component: "canton-participant", Handle: c}
	}

	t.Run("failed recreate", func(t *testing.T) {
		f := &fakeDocker{images: map[string]string{repo + ":auto": oldID}, recreateErr: errors.New("create failed")}
		e := &Engine{client: f, verifiedAt: map[string]verified{}}
		w := mk(oldID)
		if err := e.Prepare([]rollout.Workload{w}, target); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if _, err := e.Apply(w, target); err == nil {
			t.Fatal("want the recreate error")
		}
		delete(f.images, repo+":"+version)
		if need, _ := e.NeedsUpdate(w, target); !need {
			t.Fatal("a container whose recreate failed must still need the update")
		}
	})

	t.Run("manual rollback", func(t *testing.T) {
		f := &fakeDocker{images: map[string]string{repo + ":auto": oldID}}
		e := &Engine{client: f, verifiedAt: map[string]verified{}}
		w := mk(oldID)
		if err := e.Prepare([]rollout.Workload{w}, target); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if _, err := e.Apply(w, target); err != nil {
			t.Fatalf("apply: %v", err)
		}
		delete(f.images, repo+":"+version)
		if need, _ := e.NeedsUpdate(mk("sha-"+version), target); need {
			t.Fatal("a container running the confirmed image must stay up to date")
		}
		if need, _ := e.NeedsUpdate(mk(oldID), target); !need {
			t.Fatal("a container rolled back to the old image must need the update again")
		}
	})
}

// A cache written by an older agent has no image IDs and cannot be trusted.
func TestLoadVerified_OldFormatStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verified.json")
	if err := os.WriteFile(path, []byte(`{"p":"0.10.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadVerified(path); len(got) != 0 {
		t.Fatalf("want empty cache from the old format, got %v", got)
	}
}
