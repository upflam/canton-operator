package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/upflam/canton-node-operator/internal/classify"
	"github.com/upflam/canton-node-operator/internal/notify"
	"github.com/upflam/canton-node-operator/internal/release"
	"github.com/upflam/canton-node-operator/internal/rollout"
	"github.com/upflam/canton-node-operator/internal/window"
)

// webhookRecorder captures the {"text":...} payloads posted to a Slack-style webhook.
func webhookRecorder(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		texts = append(texts, payload.Text)
		mu.Unlock()
	}))
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), texts...)
	}
}

// errClassifier always errors, to exercise the fail-safe (→ alert) path.
type errClassifier struct{}

func (errClassifier) Classify(context.Context, string) (classify.Decision, string, error) {
	return classify.Auto, "", errors.New("model unavailable")
}

// fakeEngine is an in-memory rollout.Engine that records Apply calls.
type fakeEngine struct {
	workloads   []rollout.Workload
	needsUpdate map[string]bool // component -> needs update
	applied     []string        // component names in Apply call order
	applyErr    map[string]error
	prepared    []string         // component names passed to Prepare
	prepareErr  map[string]error // component -> error from a Prepare that includes it
	events      []string         // "prepare" and "apply:<component>", in call order
	statuses    []rollout.ContainerStatus
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		needsUpdate: map[string]bool{},
		applyErr:    map[string]error{},
		prepareErr:  map[string]error{},
	}
}

func (f *fakeEngine) Kind() string { return "fake" }

func (f *fakeEngine) Managed(components map[string]bool) ([]rollout.Workload, error) {
	var out []rollout.Workload
	for _, w := range f.workloads {
		if components[w.Component] {
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *fakeEngine) NeedsUpdate(w rollout.Workload, _ rollout.Target) (bool, error) {
	return f.needsUpdate[w.Component], nil
}

func (f *fakeEngine) Prepare(ws []rollout.Workload, _ rollout.Target) error {
	f.events = append(f.events, "prepare")
	var err error
	for _, w := range ws {
		f.prepared = append(f.prepared, w.Component)
		if e := f.prepareErr[w.Component]; e != nil {
			err = e
		}
	}
	return err
}

func (f *fakeEngine) Statuses(map[string]bool) ([]rollout.ContainerStatus, error) {
	return f.statuses, nil
}

func (f *fakeEngine) Apply(w rollout.Workload, _ rollout.Target) (bool, error) {
	f.events = append(f.events, "apply:"+w.Component)
	f.applied = append(f.applied, w.Component)
	err := f.applyErr[w.Component]
	return err == nil, err
}

func svServer(t *testing.T, version string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deploymentInfo":{"sv":{"version":"` + version + `"}}}`))
	}))
}

// checkerFor uses threshold 0.5 so 1-of-1 or 2-of-3 reaches consensus.
func checkerFor(t *testing.T, servers ...*httptest.Server) *release.Checker {
	t.Helper()
	urls := make([]string, len(servers))
	for i, s := range servers {
		urls[i] = s.URL
	}
	return release.New(release.Config{
		SVInfoURLs: urls,
		Threshold:  0.5,
		Components: []string{"canton-participant", "validator-app", "wallet-web-ui", "ans-web-ui"},
	})
}

func coreGroup(checker *release.Checker, clf classify.Classifier) Group {
	if clf == nil {
		clf = classify.Fixed(classify.Auto)
	}
	return Group{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true, "validator-app": true, "wallet-web-ui": true, "ans-web-ui": true},
		Resolver:   release.NewConsensusResolver(checker),
		Classifier: clf,
	}
}

func baseCfg() *Config {
	return &Config{
		Interval: time.Hour,
	}
}

func TestUpdateCycle_ConsensusApplies(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 1 || e.applied[0] != "canton-participant" {
		t.Fatalf("expected Apply for canton-participant, got %v", e.applied)
	}
}

func TestUpdateCycle_Idempotent(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = false // already up-to-date

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("up-to-date must be a no-op; applied=%v", e.applied)
	}
}

func TestUpdateCycle_PriorityOrder(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	// deliberately list validator-app first; the runner must reorder participant → validator
	e.workloads = []rollout.Workload{
		{Name: "validator-1", Component: "validator-app"},
		{Name: "participant-1", Component: "canton-participant"},
	}
	e.needsUpdate["validator-app"] = true
	e.needsUpdate["canton-participant"] = true

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	want := []string{"canton-participant", "validator-app"}
	if len(e.applied) != 2 || e.applied[0] != want[0] || e.applied[1] != want[1] {
		t.Fatalf("apply order = %v, want %v", e.applied, want)
	}
}

func TestUpdateCycle_NoConsensus(t *testing.T) {
	// Two SVs disagree → no version reaches 2/3 → no consensus.
	sv1 := svServer(t, "0.8.3")
	defer sv1.Close()
	sv2 := svServer(t, "0.9.0")
	defer sv2.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	checker := release.New(release.Config{
		SVInfoURLs: []string{sv1.URL, sv2.URL},
		Threshold:  2.0 / 3.0,
		Components: []string{"canton-participant", "validator-app"},
	})

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checker, nil), newAlertState()); err != nil {
		t.Fatalf("must return nil on no-consensus: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("no-consensus must not call Apply; applied=%v", e.applied)
	}
}

func TestUpdateCycle_CoreFailureStops(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true
	e.applyErr["canton-participant"] = errors.New("simulated pull failure")

	err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState())
	if err == nil {
		t.Fatal("core failure must return an error")
	}
	// validator-app must NOT have been applied after participant failure.
	for _, a := range e.applied {
		if a == "validator-app" {
			t.Fatal("validator-app must not be applied after canton-participant failure")
		}
	}
}

func TestUpdateCycle_OutsideWindowDefers(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	// A one-hour window starting two hours from now is closed right now.
	now := time.Now().UTC()
	s, en := now.Add(2*time.Hour), now.Add(3*time.Hour)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d", s.Hour(), s.Minute(), en.Hour(), en.Minute())
	w, err := window.Parse(spec, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Window = w

	if err := updateGroupOnce(context.Background(), cfg, notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("outside rollout window must defer (no Apply); applied=%v", e.applied)
	}
}

func TestUpdateCycle_ClassifierAlert(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, g, newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("classifier Alert must not Apply; applied=%v", e.applied)
	}
}

func TestManualReviewAlert_GroupsAffectedContainersByStack(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "testnet-participant-1", Component: "canton-participant", Stack: "testnet"},
		{Name: "devnet-participant-1", Component: "canton-participant", Stack: "devnet"},
		{Name: "testnet-validator-1", Component: "validator-app", Stack: "testnet"},
		{Name: "devnet-validator-1", Component: "validator-app", Stack: "devnet"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	got := texts()
	if len(got) != 1 {
		t.Fatalf("want one alert, got %d: %v", len(got), got)
	}
	for _, want := range []string{
		"• *devnet*: canton-participant, validator-app\n  • *testnet*: canton-participant, validator-app",
		"/validator-update-agent apply 0.8.3",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("alert missing %q; got:\n%s", want, got[0])
		}
	}
}

func TestUpdateCycle_ClassifierErrorFailsSafe(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), errClassifier{})
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, g, newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("classifier error must fail safe (no Apply); applied=%v", e.applied)
	}
}

func TestUpdateCycle_NotifiesOnSuccess(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), nil)
	g.NotesURL = "https://notes.example/splice"

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "updated to 0.8.3") || !strings.Contains(got[0], g.NotesURL) {
		t.Fatalf("want one success notice with version and notes link, got %v", got)
	}
}

func TestUpdateCycle_PreparesAllBeforeRecreate(t *testing.T) {
	sv := svServer(t, "0.11.0")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true
	e.applyErr["canton-participant"] = errors.New("did not become healthy within 2m0s")

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, coreGroup(checkerFor(t, sv), nil), newAlertState()); err == nil {
		t.Fatal("core failure must return an error")
	}
	if want := []string{"prepare", "apply:canton-participant"}; strings.Join(e.events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", e.events, want)
	}
	if strings.Join(e.prepared, ",") != "canton-participant,validator-app" {
		t.Fatalf("prepare must cover every pending component, got %v", e.prepared)
	}
}

func TestUpdateCycle_PrepareFailureTouchesNothing(t *testing.T) {
	sv := svServer(t, "0.11.0")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true
	e.prepareErr["validator-app"] = errors.New("pull validator-app:0.11.0: registry unavailable")

	state := newAlertState()
	for range 2 {
		if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, coreGroup(checkerFor(t, sv), nil), state); err != nil {
			t.Fatalf("a failed pull is retried next cycle, not an error: %v", err)
		}
	}
	if len(e.applied) != 0 {
		t.Fatalf("no container may be recreated after a failed prepare; applied=%v", e.applied)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "not started") || strings.Contains(got[0], "DEGRADED") {
		t.Fatalf("want one not-started alert across two cycles, got %v", got)
	}
}

// A failed pull in one group must not hold back the groups after it.
func TestTick_PrepareFailureDoesNotBlockLaterGroups(t *testing.T) {
	sv := svServer(t, "0.11.0")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "gateway-1", Component: "wallet-gateway"},
		{Name: "portfolio-1", Component: "splice-portfolio"},
	}
	e.needsUpdate["wallet-gateway"] = true
	e.needsUpdate["splice-portfolio"] = true
	e.prepareErr["wallet-gateway"] = errors.New("registry unavailable")

	cfg := baseCfg()
	cfg.Groups = []Group{
		{Name: "wallet-gateway", Components: map[string]bool{"wallet-gateway": true}, Resolver: fakeVersionResolver{version: "1.2.0"}, Classifier: classify.Fixed(classify.Auto)},
		{Name: "portfolio", Components: map[string]bool{"splice-portfolio": true}, Resolver: fakeVersionResolver{version: "2.0.0"}, Classifier: classify.Fixed(classify.Auto)},
	}
	if err := tick(context.Background(), cfg, notify.New(""), e, newAlertState()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if strings.Join(e.applied, ",") != "splice-portfolio" {
		t.Fatalf("portfolio must still update, applied=%v", e.applied)
	}
}

func TestUpdateCycle_PausesWhileCoreUnhealthy(t *testing.T) {
	sv := svServer(t, "0.11.0")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
		{Name: "wallet-1", Component: "wallet-web-ui"},
	}
	e.needsUpdate["validator-app"] = true // participant already recreated on 0.11.0
	e.needsUpdate["wallet-web-ui"] = true
	e.statuses = []rollout.ContainerStatus{
		{Name: "participant-1", Component: "canton-participant", Detail: "crash-looping (4 restarts)"},
		{Name: "validator-1", Component: "validator-app", Healthy: true},
	}

	state := newAlertState()
	for range 2 {
		if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, coreGroup(checkerFor(t, sv), nil), state); err != nil {
			t.Fatalf("updateGroupOnce: %v", err)
		}
	}
	if len(e.applied) != 0 || len(e.prepared) != 0 {
		t.Fatalf("nothing may be pulled or recreated while the participant is down; prepared=%v applied=%v", e.prepared, e.applied)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "paused") || !strings.Contains(got[0], "participant-1") {
		t.Fatalf("want one paused alert naming the participant, got %v", got)
	}

	e.statuses[0].Healthy = true
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, coreGroup(checkerFor(t, sv), nil), state); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if strings.Join(e.applied, ",") != "validator-app,wallet-web-ui" {
		t.Fatalf("rollout must resume once the participant recovers, applied=%v", e.applied)
	}
}

// A core failure sends one red summary and skips the remaining containers.
func TestUpdateCycle_DegradedSummaryOnCoreFailure(t *testing.T) {
	sv := svServer(t, "0.10.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
		{Name: "wallet-1", Component: "wallet-web-ui"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true
	e.needsUpdate["wallet-web-ui"] = true
	e.applyErr["canton-participant"] = errors.New("did not become healthy within 2m0s")

	g := coreGroup(checkerFor(t, sv), nil)
	g.NotesURL = "https://notes.example/splice"

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, newAlertState()); err == nil {
		t.Fatal("core failure must return an error")
	}
	for _, a := range e.applied {
		if a == "wallet-web-ui" {
			t.Fatal("wallet-web-ui must not be applied after a core failure")
		}
	}
	got := texts()
	if len(got) != 1 {
		t.Fatalf("want exactly one cycle summary, got %d: %v", len(got), got)
	}
	msg := got[0]
	if !strings.Contains(msg, "DEGRADED") || strings.Contains(msg, ":white_check_mark:") {
		t.Fatalf("summary must be a degraded alert, not a green success: %q", msg)
	}
	if !strings.Contains(msg, "canton-participant (participant-1)") {
		t.Fatalf("summary must name the failed container: %q", msg)
	}
	notUpdated := msg[strings.Index(msg, "Not updated"):]
	if !strings.Contains(notUpdated, "validator-app") || !strings.Contains(notUpdated, "wallet-web-ui") {
		t.Fatalf("summary must list the containers left on the old version: %q", msg)
	}
}

func TestApproveCommand_UsesDockerExec(t *testing.T) {
	msg := formatManualReviewAlert("Splice", "0.11.0", "", "")
	if !strings.Contains(msg, "docker exec splice-updater /validator-update-agent apply 0.11.0") {
		t.Fatalf("approve command must work without knowing the compose service name: %q", msg)
	}
}

// An approval reports its outcome: the update, or why nothing ran.
func TestApplyForced_ReportsOutcome(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true
	cfg := baseCfg()
	cfg.Webhook = hook.URL
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{version: "0.11.0"},
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.11.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if got := texts(); len(got) != 1 || !strings.Contains(got[0], "updated to 0.11.0") {
		t.Fatalf("want one success notice, got %v", got)
	}

	if err := ApplyForced(context.Background(), cfg, e, "0.10.9"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if got := texts(); len(got) != 2 || !strings.Contains(got[1], "not applied") {
		t.Fatalf("want a notice that the approval did not apply, got %v", got)
	}
}

func TestApplyForced_RefusesWhileCoreUnhealthy(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "validator-1", Component: "validator-app"},
	}
	e.needsUpdate["validator-app"] = true
	e.statuses = []rollout.ContainerStatus{{Name: "participant-1", Component: "canton-participant", Detail: "crash-looping (4 restarts)"}}
	cfg := baseCfg()
	cfg.Webhook = hook.URL
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true, "validator-app": true},
		Resolver:   fakeVersionResolver{version: "0.11.0"},
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.11.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("nothing may be recreated while the participant is down; applied=%v", e.applied)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "not healthy") || strings.Contains(got[0], ":white_check_mark:") {
		t.Fatalf("want one alert naming the unhealthy container, got %v", got)
	}
}

// A failed approval gets only its failure alert, never a green "already at that version".
func TestApplyForced_FailureIsNotReportedAsDone(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "ui-1", Component: "wallet-web-ui"}}
	e.needsUpdate["wallet-web-ui"] = true
	e.applyErr["wallet-web-ui"] = errors.New("did not become healthy")
	cfg := baseCfg()
	cfg.Webhook = hook.URL
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"wallet-web-ui": true},
		Resolver:   fakeVersionResolver{version: "0.11.0"},
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.11.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "FAILED") {
		t.Fatalf("want only the failure alert, got %v", got)
	}
}

// When the version cannot be resolved, the approval reports that instead of a mismatch.
func TestApplyForced_ResolveErrorIsAlerted(t *testing.T) {
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	cfg := baseCfg()
	cfg.Webhook = hook.URL
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{err: errors.New("scan unreachable")},
	}}

	if err := ApplyForced(context.Background(), cfg, newFakeEngine(), "0.11.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "could not be resolved") || strings.Contains(got[0], ":white_check_mark:") {
		t.Fatalf("want one alert about the unresolved version, got %v", got)
	}
}

// Alert-only tracks resolve a version but never Apply; they alert with the notes link.
func TestUpdateCycle_AlertOnlyNeverApplies(t *testing.T) {
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tags":["1.11.2","1.11.3"]}`)
	}))
	defer reg.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "gw-1", Component: "wallet-gateway"}}
	e.needsUpdate["wallet-gateway"] = true

	g := Group{
		Name:       "wallet-gateway",
		Components: map[string]bool{"wallet-gateway": true},
		Resolver:   release.NewRegistryResolver(reg.URL),
		Classifier: classify.Fixed(classify.Alert),
		NotesURL:   "https://notes.example/gateway",
	}
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, newAlertState()); err != nil {
		t.Fatalf("updateGroupOnce: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("alert-only track must not Apply; applied=%v", e.applied)
	}
	got := texts()
	if len(got) != 1 || !strings.Contains(got[0], "attention") || !strings.Contains(got[0], g.NotesURL) {
		t.Fatalf("want one manual-review alert with notes link, got %v", got)
	}
}

// One tick drives both the consensus core group and a registry-resolved utilities
// group, each to its own version.
func TestTick_MultiGroup(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	// utilities registry: latest tag 0.14.5
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tags":["0.14.0","0.14.5","0.14.4"]}`)
	}))
	defer reg.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "participant-1", Component: "canton-participant"},
		{Name: "frontend-1", Component: "frontend"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["frontend"] = true

	cfg := baseCfg()
	cfg.Groups = []Group{
		coreGroup(checkerFor(t, sv), nil),
		{
			Name:       "utilities",
			Components: map[string]bool{"frontend": true, "utilities-darsyncer-client": true},
			Resolver:   release.NewRegistryResolver(reg.URL),
			Classifier: classify.Fixed(classify.Auto),
		},
	}

	if err := tick(context.Background(), cfg, notify.New(""), e, newAlertState()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(e.applied) != 2 {
		t.Fatalf("expected both groups applied, got %v", e.applied)
	}
	// core is processed before utilities.
	if e.applied[0] != "canton-participant" || e.applied[1] != "frontend" {
		t.Fatalf("apply order = %v, want [canton-participant frontend]", e.applied)
	}
}

// --- Alert dedup + 48h auto-approve ---

func TestAlertDedup_SendsOnFirstCall(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	state := newAlertState()

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := texts(); len(got) != 1 {
		t.Fatalf("expected 1 alert on first call, got %d", len(got))
	}
}

func TestAlertDedup_SuppressesWithin30min(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	state := newAlertState()
	base := time.Now()
	state.now = func() time.Time { return base }

	// First call at t=0: sends.
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Second call at t=10min: suppressed (< 30min).
	state.now = func() time.Time { return base.Add(10 * time.Minute) }
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := texts(); len(got) != 1 {
		t.Fatalf("expected 1 alert (second suppressed), got %d: %v", len(got), got)
	}
}

func TestAlertDedup_ResendsAfter30min(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()
	hook, texts := webhookRecorder(t)
	defer hook.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	state := newAlertState()
	base := time.Now()
	state.now = func() time.Time { return base }

	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 31 minutes later: dedup window expired, resend.
	state.now = func() time.Time { return base.Add(31 * time.Minute) }
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(hook.URL), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := texts(); len(got) != 2 {
		t.Fatalf("expected 2 alerts (resend after 30min), got %d: %v", len(got), got)
	}
}

func TestAutoApprove_AfterTimeout_ForceApplies(t *testing.T) {
	sv := svServer(t, "0.8.3")
	defer sv.Close()

	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	g := coreGroup(checkerFor(t, sv), classify.Fixed(classify.Alert))
	state := newAlertState()
	base := time.Now()
	state.now = func() time.Time { return base }

	// First call at t=0: alert sent, no apply.
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatal("should not apply before 48h window expires")
	}

	// 49 hours later: auto-approve kicks in, apply proceeds.
	state.now = func() time.Time { return base.Add(49 * time.Hour) }
	if err := updateGroupOnce(context.Background(), baseCfg(), notify.New(""), e, g, state); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(e.applied) != 1 || e.applied[0] != "canton-participant" {
		t.Fatalf("expected auto-apply after 48h, got %v", e.applied)
	}
}

// --- ApplyForced ---

// fakeVersionResolver returns a fixed version (and optionally Skip).
type fakeVersionResolver struct {
	version string
	skip    bool
	err     error
}

func (r fakeVersionResolver) Resolve(context.Context) (release.Resolution, error) {
	if r.err != nil {
		return release.Resolution{}, r.err
	}
	if r.skip {
		return release.Resolution{Version: r.version, Skip: true, Reason: "no consensus"}, nil
	}
	return release.Resolution{Version: r.version}, nil
}

func TestApplyForced_AppliesMatchingVersion(t *testing.T) {
	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	cfg := baseCfg()
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{version: "0.9.0"},
		Classifier: classify.Fixed(classify.Alert), // classifier bypassed by ApplyForced
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.9.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if len(e.applied) != 1 || e.applied[0] != "canton-participant" {
		t.Fatalf("expected canton-participant applied, got %v", e.applied)
	}
}

// Approving from Slack stages every component before recreating any of them.
func TestApplyForced_PreparesAllBeforeRecreate(t *testing.T) {
	e := newFakeEngine()
	e.workloads = []rollout.Workload{
		{Name: "validator-1", Component: "validator-app"},
		{Name: "participant-1", Component: "canton-participant"},
	}
	e.needsUpdate["canton-participant"] = true
	e.needsUpdate["validator-app"] = true
	e.applyErr["canton-participant"] = errors.New("did not become healthy within 2m0s")

	cfg := baseCfg()
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true, "validator-app": true},
		Resolver:   fakeVersionResolver{version: "0.11.0"},
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.11.0"); err == nil {
		t.Fatal("core failure must return an error")
	}
	if want := []string{"prepare", "apply:canton-participant"}; strings.Join(e.events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", e.events, want)
	}
	if strings.Join(e.prepared, ",") != "canton-participant,validator-app" {
		t.Fatalf("prepare must cover every pending component, got %v", e.prepared)
	}
}

func TestApplyForced_SkipsWrongVersion(t *testing.T) {
	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	cfg := baseCfg()
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{version: "0.8.3"}, // current target differs
		Classifier: classify.Fixed(classify.Auto),
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.9.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if len(e.applied) != 0 {
		t.Fatalf("wrong-version group must not apply; applied=%v", e.applied)
	}
}

func TestApplyForced_BypassesWindow(t *testing.T) {
	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	// A rollout window that is currently closed.
	now := time.Now().UTC()
	s, en := now.Add(2*time.Hour), now.Add(3*time.Hour)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d", s.Hour(), s.Minute(), en.Hour(), en.Minute())
	w, err := window.Parse(spec, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Window = w
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{version: "0.9.0"},
		Classifier: classify.Fixed(classify.Auto),
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.9.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if len(e.applied) != 1 {
		t.Fatalf("ApplyForced must ignore rollout window; applied=%v", e.applied)
	}
}

func TestApplyForced_AppliesWithNoConsensus(t *testing.T) {
	e := newFakeEngine()
	e.workloads = []rollout.Workload{{Name: "participant-1", Component: "canton-participant"}}
	e.needsUpdate["canton-participant"] = true

	cfg := baseCfg()
	cfg.Groups = []Group{{
		Name:       "Splice",
		Components: map[string]bool{"canton-participant": true},
		Resolver:   fakeVersionResolver{version: "0.9.0", skip: true}, // Skip=true, like no consensus
		Classifier: classify.Fixed(classify.Auto),
	}}

	if err := ApplyForced(context.Background(), cfg, e, "0.9.0"); err != nil {
		t.Fatalf("ApplyForced: %v", err)
	}
	if len(e.applied) != 1 {
		t.Fatalf("ApplyForced must apply even without consensus; applied=%v", e.applied)
	}
}
