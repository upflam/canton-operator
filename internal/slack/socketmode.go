package slack

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

// Run dispatches "approve_upgrade" clicks over Socket Mode (outbound only) to
// onApprove. Blocks until ctx is cancelled or the connection fails.
func Run(ctx context.Context, appToken string, onApprove func(ctx context.Context, version string) error) error {
	api := slackapi.New("", slackapi.OptionAppLevelToken(appToken))
	client := socketmode.New(api)

	var mu sync.Mutex
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt, ok := <-client.Events:
				if !ok {
					return
				}
				if evt.Type != socketmode.EventTypeInteractive {
					continue
				}
				if evt.Request != nil {
					client.Ack(*evt.Request)
				}
				cb, version := dispatchInteractive(evt.Data)
				if version == "" {
					continue
				}
				slog.Info("slack: approve button clicked — applying " + version)
				go markApproved(ctx, cb, version)
				go func() {
					mu.Lock()
					defer mu.Unlock()
					if err := onApprove(context.Background(), version); err != nil {
						slog.Error("slack: apply failed", slog.String("version", version), slog.Any("err", err))
					}
				}()
			}
		}
	}()

	return client.RunContext(ctx)
}

// dispatchInteractive returns the callback and its approve_upgrade version, or "".
func dispatchInteractive(data any) (slackapi.InteractionCallback, string) {
	cb, ok := data.(slackapi.InteractionCallback)
	if !ok {
		return cb, ""
	}
	if cb.Type != slackapi.InteractionTypeBlockActions {
		return cb, ""
	}
	for _, action := range cb.ActionCallback.BlockActions {
		if action.ActionID == "approve_upgrade" && action.Value != "" {
			return cb, action.Value
		}
	}
	return cb, ""
}

// markApproved replaces the Approve button with who approved; best-effort.
func markApproved(ctx context.Context, cb slackapi.InteractionCallback, version string) {
	if cb.ResponseURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	blocks := approvedBlocks(cb.Message.Blocks.BlockSet, cb.User.ID, version)
	msg := &slackapi.WebhookMessage{
		Text:            cb.Message.Text,
		Blocks:          &slackapi.Blocks{BlockSet: blocks},
		ReplaceOriginal: true,
	}
	if err := slackapi.PostWebhookContext(ctx, cb.ResponseURL, msg); err != nil {
		slog.Warn("slack: could not mark alert as approved", slog.String("version", version), slog.Any("err", err))
	}
}

func approvedBlocks(blocks []slackapi.Block, userID, version string) []slackapi.Block {
	out := make([]slackapi.Block, 0, len(blocks)+1)
	for _, b := range blocks {
		if b.BlockType() == slackapi.MBTAction {
			continue
		}
		out = append(out, b)
	}
	who := "someone"
	if userID != "" {
		who = fmt.Sprintf("<@%s>", userID)
	}
	text := fmt.Sprintf(":white_check_mark: Approved by %s, applying %s", who, version)
	return append(out, slackapi.NewContextBlock("", slackapi.NewTextBlockObject(slackapi.MarkdownType, text, false, false)))
}
