package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/upflam/canton-node-operator/internal/classify"
	"github.com/upflam/canton-node-operator/internal/config"
	"github.com/upflam/canton-node-operator/internal/notify"
	"github.com/upflam/canton-node-operator/internal/release"
	"github.com/upflam/canton-node-operator/internal/rollout"
	slackh "github.com/upflam/canton-node-operator/internal/slack"
	"github.com/upflam/canton-node-operator/internal/window"
)

// Lower runs first; anything unlisted runs last (immediately, no ordering constraint).
var updatePriority = map[string]int{
	"canton-participant": 0,
	"validator-app":      1,
}

func priorityOf(short string) int {
	if p, ok := updatePriority[short]; ok {
		return p
	}
	return 2
}

// Group is a set of components that share a target-version source.
type Group struct {
	Name       string
	Components map[string]bool
	Resolver   release.VersionResolver
	Classifier classify.Classifier
	NotesURL   string // linked in Slack alerts (may be empty)
}

type Config struct {
	Webhook             string
	Interval            time.Duration
	Window              window.Window
	Groups              []Group
	SlackAppToken       string
	AIClassifierURL     string
	AIClassifierAPIKey  string
	HealthWatchInterval time.Duration
}

const (
	coreNotesURL          = "https://docs.canton.network/global-synchronizer/release-notes/splice"
	walletGatewayTagsURL  = "https://ghcr.io/v2/digital-asset/wallet-gateway/docker/wallet-gateway/tags/list"
	walletGatewayNotesURL = "https://docs.canton.network/integrations/release-notes/wallet-gateway-releases"
	portfolioTagsURL      = "https://ghcr.io/v2/digital-asset/splice-portfolio/docker/splice-portfolio/tags/list"

	alertDedupInterval = 30 * time.Minute
	autoApproveAfter   = 48 * time.Hour

	// minPollInterval protects SV /info endpoints from a mistyped POLL_INTERVAL.
	minPollInterval = 5 * time.Minute
)

// alertState tracks per-(group, version) alert dedup and the 48h auto-approval.
type alertState struct {
	now          func() time.Time
	mu           sync.Mutex
	lastAlertAt  map[string]time.Time
	firstAlertAt map[string]time.Time
}

func newAlertState() *alertState {
	return &alertState{
		now:          time.Now,
		lastAlertAt:  make(map[string]time.Time),
		firstAlertAt: make(map[string]time.Time),
	}
}

// recordManualReview returns autoApprove once 48h have passed since the first
// alert, and send when the dedup interval has elapsed since the last one.
func (s *alertState) recordManualReview(key string) (send, autoApprove bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	first, ok := s.firstAlertAt[key]
	if !ok {
		s.firstAlertAt[key] = now
		first = now
	}
	if now.Sub(first) >= autoApproveAfter {
		return false, true
	}
	last := s.lastAlertAt[key]
	if now.Sub(last) >= alertDedupInterval {
		s.lastAlertAt[key] = now
		return true, false
	}
	return false, false
}

// due rate-limits alerts for key to one per alertDedupInterval.
func (s *alertState) due(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if last, ok := s.lastAlertAt[key]; ok && now.Sub(last) < alertDedupInterval {
		return false
	}
	s.lastAlertAt[key] = now
	return true
}

// Build assembles the runtime Config.
func Build(cfg *config.Config) (*Config, error) {
	groups, err := buildGroups(cfg)
	if err != nil {
		return nil, err
	}
	interval := cfg.Interval
	if interval < minPollInterval {
		slog.Warn("POLL_INTERVAL below minimum; clamping",
			slog.String("requested", interval.String()),
			slog.String("min", minPollInterval.String()))
		interval = minPollInterval
	}
	return &Config{
		Webhook:             cfg.Webhook,
		Interval:            interval,
		Window:              cfg.Window,
		Groups:              groups,
		SlackAppToken:       cfg.SlackAppToken,
		AIClassifierURL:     cfg.AIClassifierURL,
		AIClassifierAPIKey:  cfg.AIClassifierAPIKey,
		HealthWatchInterval: cfg.HealthWatchInterval,
	}, nil
}

func buildGroups(cfg *config.Config) ([]Group, error) {
	newClassifier, err := classifierFactory(cfg)
	if err != nil {
		return nil, err
	}

	checker := release.New(release.Config{
		SeedScanURL: cfg.SVSeedScanURL,
		Components:  []string{"canton-participant", "validator-app", "wallet-web-ui", "ans-web-ui"},
	})

	// wallet-gateway and portfolio have no parseable notes page, so they always auto-apply.
	autoFixed := classify.Fixed(classify.Auto)

	// Strip sentences about add-ons that have their own groups from core notes.
	coreExclude := []string{"wallet-gateway", "wallet gateway", "portfolio", "Portfolio UI", "Wallet Gateway"}

	return []Group{
		{
			Name:       "Splice",
			Components: map[string]bool{"canton-participant": true, "validator-app": true, "wallet-web-ui": true, "ans-web-ui": true},
			Resolver:   release.NewConsensusResolver(checker),
			Classifier: newClassifier(classify.SpliceScheme(coreNotesURL), coreExclude...),
			NotesURL:   coreNotesURL,
		},
		{
			Name:       "wallet-gateway",
			Components: map[string]bool{"wallet-gateway": true},
			Resolver:   release.NewRegistryResolver(walletGatewayTagsURL),
			Classifier: autoFixed,
			NotesURL:   walletGatewayNotesURL,
		},
		{
			Name:       "portfolio",
			Components: map[string]bool{"splice-portfolio": true},
			Resolver:   release.NewRegistryResolver(portfolioTagsURL),
			Classifier: autoFixed,
		},
	}, nil
}

func classifierFactory(cfg *config.Config) (func(classify.NotesScheme, ...string) classify.Classifier, error) {
	switch cfg.UpdateMode {
	case "always":
		return func(classify.NotesScheme, ...string) classify.Classifier { return classify.Fixed(classify.Auto) }, nil
	case "ai":
		slog.Info("ai classifier initialised", slog.String("url", func() string {
			if cfg.AIClassifierURL != "" {
				return cfg.AIClassifierURL
			}
			return "http://localhost:8000"
		}()))
		return func(s classify.NotesScheme, excludeTerms ...string) classify.Classifier {
			return classify.Cached(classify.NewLaya(cfg.AIClassifierURL, cfg.AIClassifierAPIKey, s, excludeTerms...))
		}, nil
	default:
		return nil, fmt.Errorf("unknown UPDATE_MODE %q: use \"always\" (default) or \"ai\"", cfg.UpdateMode)
	}
}

func Run(cfg *Config, e rollout.Engine) {
	n := notify.New(cfg.Webhook)
	state := newAlertState()

	// A signal mid-tick lets the tick finish so a recreate is never interrupted.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.SlackAppToken != "" {
		go func() {
			if err := slackh.Run(ctx, cfg.SlackAppToken, func(ctx context.Context, version string) error {
				return ApplyForced(ctx, cfg, e, version)
			}); err != nil && ctx.Err() == nil {
				slog.Error("socket mode stopped", slog.Any("err", err))
			}
		}()
	}

	if cfg.HealthWatchInterval > 0 {
		if sr, ok := e.(statusReporter); ok {
			go healthWatch(ctx, sr, n, allComponents(cfg.Groups), cfg.HealthWatchInterval, time.Now)
			slog.Info("health-watch started", slog.String("interval", cfg.HealthWatchInterval.String()))
		}
	}

	groupNames := make([]string, len(cfg.Groups))
	for i, g := range cfg.Groups {
		groupNames[i] = g.Name
	}
	slog.Info("agent started",
		slog.String("engine", e.Kind()),
		slog.String("groups", strings.Join(groupNames, ",")),
		slog.String("interval", cfg.Interval.String()),
		slog.String("rolloutWindow", cfg.Window.String()),
	)
	if cfg.Webhook == "" {
		slog.Info("slack: SLACK_WEBHOOK_URL not set — alerts will be logged only")
	}

	for {
		if err := tick(ctx, cfg, n, e, state); err != nil {
			slog.Error("tick error", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			slog.Info("shutdown signal received — exiting")
			return
		case <-time.After(cfg.Interval):
		}
	}
}

func tick(ctx context.Context, cfg *Config, n *notify.Notifier, e rollout.Engine, state *alertState) error {
	for _, g := range cfg.Groups {
		if err := updateGroupOnce(ctx, cfg, n, e, g, state); err != nil {
			return err
		}
	}
	return nil
}

func updateGroupOnce(ctx context.Context, cfg *Config, n *notify.Notifier, e rollout.Engine, g Group, state *alertState) error {
	res, err := g.Resolver.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("%s: resolve version: %w", g.Name, err)
	}

	workloads, err := e.Managed(g.Components)
	if err != nil {
		return fmt.Errorf("%s: discovery: %w", g.Name, err)
	}
	if len(workloads) == 0 {
		return nil
	}

	sort.SliceStable(workloads, func(i, j int) bool {
		return priorityOf(workloads[i].Component) < priorityOf(workloads[j].Component)
	})

	target := rollout.Target{Version: res.Version}

	if res.Skip {
		var pendingCount int
		if res.Version != "" {
			for _, w := range workloads {
				if need, err := e.NeedsUpdate(w, target); err == nil && need {
					pendingCount++
				}
			}
		}
		if pendingCount > 0 {
			slog.Info(fmt.Sprintf("%s: waiting for consensus on %s — %d container(s) pending", g.Name, res.Version, pendingCount))
		} else {
			slog.Info(fmt.Sprintf("%s: %s", g.Name, res.Reason))
		}
		return nil
	}

	var pending []rollout.Workload
	for _, w := range workloads {
		need, err := e.NeedsUpdate(w, target)
		if err != nil {
			return fmt.Errorf("%s: needs-update check (%s): %w", g.Name, w.Component, err)
		}
		if need {
			pending = append(pending, w)
		}
	}
	if len(pending) == 0 {
		slog.Info(fmt.Sprintf("%s: all containers at %s", g.Name, target.Version))
		return nil
	}

	upToDate := len(workloads) - len(pending)
	if upToDate > 0 {
		slog.Info(fmt.Sprintf("%s: %s — updating %d, %d already current", g.Name, res.Version, len(pending), upToDate))
	} else {
		slog.Info(fmt.Sprintf("%s: %s — updating %d container(s)", g.Name, res.Version, len(pending)))
	}

	if !cfg.Window.Open(time.Now()) {
		slog.Info(fmt.Sprintf("%s: %s deferred — outside rollout window", g.Name, res.Version))
		return nil
	}

	classifier := g.Classifier
	if classifier == nil {
		classifier = classify.Fixed(classify.Auto)
	}
	decision, _, err := classifier.Classify(ctx, res.Version)
	if err != nil {
		slog.Warn(fmt.Sprintf("%s: classifier error — defaulting to alert", g.Name), slog.Any("err", err))
		decision = classify.Alert
	}

	if decision != classify.Auto {
		key := "review:" + g.Name + ":" + res.Version
		send, autoApprove := state.recordManualReview(key)
		if autoApprove {
			slog.Info(fmt.Sprintf("%s: auto-applying %s — 48 hours elapsed with no manual action", g.Name, res.Version))
		} else {
			if send {
				targets := groupByStack(pending)
				if cfg.SlackAppToken != "" {
					summary := fmt.Sprintf("%s: %s requires attention before upgrading — %d container(s) in %s",
						g.Name, res.Version, len(pending), strings.Join(stackNames(pending), ", "))
					n.AlertBlocks(summary, buildApproveBlocks(g.Name, res.Version, g.NotesURL, targets))
				} else {
					n.Alert("%s", formatManualReviewAlert(g.Name, res.Version, g.NotesURL, targets))
				}
			}
			return nil
		}
	}

	// A sick core container at the target means an earlier attempt failed; don't spread it.
	if sick := unhealthyCore(e, g.Components, workloads, pending); len(sick) > 0 {
		slog.Warn(fmt.Sprintf("%s: %s paused — %s", g.Name, res.Version, strings.Join(sick, "; ")))
		if state.due("paused:" + g.Name + ":" + res.Version) {
			n.Alert("*%s* update to %s paused — not healthy:\n  • %s\n\nThe update resumes once these recover.", g.Name, res.Version, strings.Join(sick, "\n  • "))
		}
		return nil
	}

	if err := e.Prepare(pending, target); err != nil {
		slog.Warn(fmt.Sprintf("%s: prepare %s failed", g.Name, res.Version), slog.Any("err", err))
		if state.due("prepare:" + g.Name + ":" + res.Version) {
			n.Alert("*%s* update to %s not started — pulling or tagging images failed: %v\n\nNo container was touched; retrying next cycle.", g.Name, res.Version, err)
		}
		return nil
	}

	var applied []rollout.Workload
	var failed []string
	var notAttempted []rollout.Workload
	coreFailed := false
	for i, w := range pending {
		recreated, err := applyOne(e, w, target)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%s): %v", w.Component, w.Name, err))
			// A core failure leaves a mixed-version node; stop before touching the rest.
			if isCore(w.Component) {
				coreFailed = true
				notAttempted = pending[i+1:]
				break
			}
			continue
		}
		if recreated {
			applied = append(applied, w)
		}
	}

	// One summary per group, red if anything failed.
	switch {
	case len(failed) > 0:
		n.Alert("%s", formatDegradedNotice(g.Name, res.Version, applied, failed, notAttempted, g.NotesURL))
	case len(applied) > 0:
		n.Notify("%s", formatUpdatedNotice(g.Name, res.Version, applied, g.NotesURL))
	}
	if coreFailed {
		return fmt.Errorf("stopping: %s update failed on validator-app or canton-participant", g.Name)
	}
	return nil
}

func applyOne(e rollout.Engine, w rollout.Workload, target rollout.Target) (bool, error) {
	slog.Info(fmt.Sprintf("updating %s to %s", w.Component, target.Version))
	recreated, err := e.Apply(w, target)
	if err != nil {
		return false, err
	}
	if recreated {
		slog.Info(fmt.Sprintf("%s updated to %s", w.Component, target.Version))
	} else {
		slog.Info(fmt.Sprintf("%s synced — image unchanged, no recreate", w.Component))
	}
	return recreated, nil
}

func formatUpdatedNotice(group, version string, applied []rollout.Workload, notesURL string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%s* has been auto-updated to %s.", group, version)
	fmt.Fprintf(&sb, "\n\nUpdated:\n%s", groupByStack(applied))
	if notesURL != "" {
		fmt.Fprintf(&sb, "\n\nRelease notes:\n%s", notesURL)
	}
	return sb.String()
}

func formatDegradedNotice(group, version string, applied []rollout.Workload, failed []string, notAttempted []rollout.Workload, notesURL string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%s* update to %s is INCOMPLETE — node(s) DEGRADED (NO rollback).", group, version)
	fmt.Fprintf(&sb, "\n\nFAILED:\n  • %s", strings.Join(failed, "\n  • "))
	if len(applied) > 0 {
		fmt.Fprintf(&sb, "\n\nUpdated:\n%s", groupByStack(applied))
	}
	if len(notAttempted) > 0 {
		fmt.Fprintf(&sb, "\n\nNot updated (still on the old version):\n%s", groupByStack(notAttempted))
	}
	fmt.Fprintf(&sb, "\n\nEvery :auto tag already points at %s, so after fixing the cause `docker compose up -d` brings the stack up on one version.", version)
	if notesURL != "" {
		fmt.Fprintf(&sb, "\n\nRelease notes:\n%s", notesURL)
	}
	return sb.String()
}

func formatManualReviewAlert(group, version, notesURL, targets string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%s* version %s may require attention before upgrading.", group, version)
	if targets != "" {
		fmt.Fprintf(&sb, "\n\nAffected:\n%s", targets)
	}
	if notesURL != "" {
		fmt.Fprintf(&sb, "\n\nCheck the release notes:\n%s", notesURL)
	}
	fmt.Fprintf(&sb, "\n\nAfter reviewing, approve with:\n  docker exec splice-updater /validator-update-agent apply %s", version)
	fmt.Fprintf(&sb, "\n\nWill auto-upgrade in 48 hours if no action is taken.")
	return sb.String()
}

// groupByStack keys a workload outside compose by its container name.
func groupByStack(ws []rollout.Workload) string {
	components := map[string][]string{}
	for _, w := range ws {
		key := stackOf(w)
		components[key] = append(components[key], w.Component)
	}
	lines := make([]string, 0, len(components))
	for _, s := range stackNames(ws) {
		lines = append(lines, fmt.Sprintf("  • *%s*: %s", s, strings.Join(components[s], ", ")))
	}
	return strings.Join(lines, "\n")
}

func stackNames(ws []rollout.Workload) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range ws {
		if s := stackOf(w); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func stackOf(w rollout.Workload) string {
	if w.Stack != "" {
		return w.Stack
	}
	return w.Name
}

func buildApproveBlocks(group, version, notesURL, targets string) []any {
	text := notify.AlertPrefix + fmt.Sprintf("*%s* version %s may require attention before upgrading.", group, version)
	if targets != "" {
		text += "\n\nAffected:\n" + targets
	}
	if notesURL != "" {
		text += "\n\nCheck the release notes:\n" + notesURL
	}
	contextText := fmt.Sprintf("Will auto-upgrade in 48 hours if no action taken. CLI: `docker exec splice-updater /validator-update-agent apply %s`", version)
	return []any{
		map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": text},
		},
		map[string]any{
			"type": "actions",
			"elements": []any{
				map[string]any{
					"type":      "button",
					"text":      map[string]any{"type": "plain_text", "text": "Approve upgrade"},
					"style":     "primary",
					"action_id": "approve_upgrade",
					"value":     version,
				},
			},
		},
		map[string]any{
			"type": "context",
			"elements": []any{
				map[string]any{"type": "mrkdwn", "text": contextText},
			},
		},
	}
}

// ApplyForced applies version to every group resolving to it, bypassing the
// classifier and rollout window.
func ApplyForced(ctx context.Context, cfg *Config, e rollout.Engine, version string) error {
	n := notify.New(cfg.Webhook)
	var applied, skipped, matched, unresolved, failures int
	for _, g := range cfg.Groups {
		res, err := g.Resolver.Resolve(ctx)
		if err != nil {
			slog.Warn(fmt.Sprintf("%s: resolve error — skipping", g.Name), slog.Any("err", err))
			skipped++
			unresolved++
			continue
		}
		if res.Version != version {
			slog.Info(fmt.Sprintf("%s: target is %q — skipping", g.Name, res.Version))
			skipped++
			continue
		}

		workloads, err := e.Managed(g.Components)
		if err != nil {
			return fmt.Errorf("%s: discovery: %w", g.Name, err)
		}
		if len(workloads) == 0 {
			slog.Info(fmt.Sprintf("%s: no containers found — skipping", g.Name))
			skipped++
			continue
		}

		matched++
		sort.SliceStable(workloads, func(i, j int) bool {
			return priorityOf(workloads[i].Component) < priorityOf(workloads[j].Component)
		})

		target := rollout.Target{Version: version}
		var pending []rollout.Workload
		for _, w := range workloads {
			need, err := e.NeedsUpdate(w, target)
			if err != nil {
				return fmt.Errorf("%s: needs-update check (%s): %w", g.Name, w.Component, err)
			}
			if !need {
				slog.Info(fmt.Sprintf("%s: %s already at %s", g.Name, w.Component, version))
				continue
			}
			pending = append(pending, w)
		}
		if len(pending) == 0 {
			continue
		}
		if sick := unhealthyCore(e, g.Components, workloads, pending); len(sick) > 0 {
			n.Alert("Approval for %s not applied to *%s* — not healthy:\n  • %s\n\nFix these first, then approve again.", version, g.Name, strings.Join(sick, "\n  • "))
			failures++
			continue
		}
		if err := e.Prepare(pending, target); err != nil {
			n.Alert("*%s* update to %s not started — pulling or tagging images failed: %v\n\nNo container was touched.", g.Name, version, err)
			return fmt.Errorf("%s: prepare %s: %w", g.Name, version, err)
		}
		var groupApplied []rollout.Workload
		groupFailed := false
		for _, w := range pending {
			slog.Info(fmt.Sprintf("%s: applying %s to %s", g.Name, version, w.Component))
			recreated, err := e.Apply(w, target)
			if err != nil {
				n.Alert("apply %s (%s) FAILED: %v — no rollback", w.Component, w.Name, err)
				if isCore(w.Component) {
					return fmt.Errorf("stopping: %s apply failed: %w", w.Component, err)
				}
				groupFailed = true
				failures++
				continue
			}
			if recreated {
				slog.Info(fmt.Sprintf("%s: %s updated to %s", g.Name, w.Component, version))
				groupApplied = append(groupApplied, w)
			}
		}
		applied += len(groupApplied)
		if !groupFailed && len(groupApplied) > 0 {
			n.Notify("*%s* updated to %s after approval.\n\nUpdated:\n%s", g.Name, version, groupByStack(groupApplied))
		}
	}
	slog.Info(fmt.Sprintf("apply done — %d container(s) updated, %d group(s) skipped", applied, skipped))
	switch {
	case failures > 0:
		// Each failure has already been alerted.
	case matched == 0 && unresolved > 0:
		n.Alert("Approval for %s not applied: the target version could not be resolved for %d group(s). Approve again later.", version, unresolved)
	case matched == 0:
		n.Info("Approval for %s not applied: no group targets that version now.", version)
	case applied == 0:
		n.Info("Approval for %s: every container is already at that version.", version)
	}
	return nil
}

func isCore(component string) bool {
	return component == "validator-app" || component == "canton-participant"
}

// unhealthyCore never blocks when the engine can't report health.
func unhealthyCore(e rollout.Engine, components map[string]bool, workloads, pending []rollout.Workload) []string {
	sr, ok := e.(statusReporter)
	if !ok {
		return nil
	}
	statuses, err := sr.Statuses(components)
	if err != nil {
		slog.Warn("core health check failed — continuing", slog.Any("err", err))
		return nil
	}
	isPending := map[string]bool{}
	for _, w := range pending {
		isPending[w.Name] = true
	}
	managed := map[string]bool{}
	for _, w := range workloads {
		managed[w.Name] = true
	}
	var sick []string
	for _, st := range statuses {
		if managed[st.Name] && !isPending[st.Name] && isCore(st.Component) && !st.Healthy {
			sick = append(sick, fmt.Sprintf("%s (%s): %s", st.Component, st.Name, st.Detail))
		}
	}
	return sick
}
