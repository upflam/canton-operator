package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	slackapi "github.com/slack-go/slack"
)

func TestDispatchInteractive_ApproveUpgrade(t *testing.T) {
	cb := slackapi.InteractionCallback{
		Type: slackapi.InteractionTypeBlockActions,
		ActionCallback: slackapi.ActionCallbacks{
			BlockActions: []*slackapi.BlockAction{
				{ActionID: "approve_upgrade", Value: "0.9.0"},
			},
		},
	}
	if _, got := dispatchInteractive(cb); got != "0.9.0" {
		t.Fatalf("expected 0.9.0, got %q", got)
	}
}

func TestDispatchInteractive_UnknownAction(t *testing.T) {
	cb := slackapi.InteractionCallback{
		Type: slackapi.InteractionTypeBlockActions,
		ActionCallback: slackapi.ActionCallbacks{
			BlockActions: []*slackapi.BlockAction{
				{ActionID: "other_action", Value: "v1.0"},
			},
		},
	}
	if _, got := dispatchInteractive(cb); got != "" {
		t.Fatalf("expected empty for unknown action, got %q", got)
	}
}

func TestDispatchInteractive_EmptyValue(t *testing.T) {
	cb := slackapi.InteractionCallback{
		Type: slackapi.InteractionTypeBlockActions,
		ActionCallback: slackapi.ActionCallbacks{
			BlockActions: []*slackapi.BlockAction{
				{ActionID: "approve_upgrade", Value: ""},
			},
		},
	}
	if _, got := dispatchInteractive(cb); got != "" {
		t.Fatalf("expected empty for blank value, got %q", got)
	}
}

func TestDispatchInteractive_NonCallbackData(t *testing.T) {
	if _, got := dispatchInteractive("not a callback"); got != "" {
		t.Fatalf("expected empty for non-callback data, got %q", got)
	}
}

func TestApprovedBlocks_DropsButtonAndNamesApprover(t *testing.T) {
	section := slackapi.NewSectionBlock(slackapi.NewTextBlockObject(slackapi.MarkdownType, "alert", false, false), nil, nil)
	button := slackapi.NewButtonBlockElement("approve_upgrade", "0.9.0", slackapi.NewTextBlockObject(slackapi.PlainTextType, "Approve upgrade", false, false))
	actions := slackapi.NewActionBlock("", button)

	got := approvedBlocks([]slackapi.Block{section, actions}, "U123", "0.9.0")

	if len(got) != 2 {
		t.Fatalf("expected section + context, got %d blocks", len(got))
	}
	if got[0] != section {
		t.Fatalf("expected original section kept first")
	}
	ctxBlock, ok := got[1].(*slackapi.ContextBlock)
	if !ok {
		t.Fatalf("expected context block, got %T", got[1])
	}
	text := ctxBlock.ContextElements.Elements[0].(*slackapi.TextBlockObject).Text
	if !strings.Contains(text, "<@U123>") || !strings.Contains(text, "0.9.0") {
		t.Fatalf("unexpected approval text %q", text)
	}
}

func TestMarkApproved_ReplacesOriginal(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
	}))
	defer srv.Close()

	cb := slackapi.InteractionCallback{ResponseURL: srv.URL, User: slackapi.User{ID: "U123"}}
	markApproved(context.Background(), cb, "0.9.0")

	if body["replace_original"] != true {
		t.Fatalf("expected replace_original=true, got %v", body["replace_original"])
	}
	if !strings.Contains(fmt.Sprint(body["blocks"]), "Approved by <@U123>") {
		t.Fatalf("expected approval context in blocks, got %v", body["blocks"])
	}
}
