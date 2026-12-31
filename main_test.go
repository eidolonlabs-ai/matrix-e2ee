package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestLoadRuntimeSecrets_RequiresBothByDefault(t *testing.T) {
	_, _, err := loadRuntimeSecrets(func(string) string { return "" })
	if err == nil {
		t.Fatal("expected error when both secrets are missing")
	}

	_, _, err = loadRuntimeSecrets(func(k string) string {
		if k == "MATRIX_E2EE_PICKLE_KEY" {
			return "my-pickle-key"
		}
		return ""
	})
	if err == nil {
		t.Fatal("expected error when MATRIX_E2EE_SECRET is missing")
	}

	_, _, err = loadRuntimeSecrets(func(k string) string {
		if k == "MATRIX_E2EE_SECRET" {
			return "my-secret"
		}
		return ""
	})
	if err == nil {
		t.Fatal("expected error when MATRIX_E2EE_PICKLE_KEY is missing")
	}

	pickleKey, secret, err := loadRuntimeSecrets(func(k string) string {
		switch k {
		case "MATRIX_E2EE_PICKLE_KEY":
			return "prod-pickle-key"
		case "MATRIX_E2EE_SECRET":
			return "prod-secret"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("unexpected error with both secrets set: %v", err)
	}
	if len(pickleKey) != 32 {
		t.Fatalf("expected 32-byte sha256 pickle key, got %d", len(pickleKey))
	}
	if secret != "prod-secret" {
		t.Fatalf("expected secret prod-secret, got %q", secret)
	}
}

func TestLoadRuntimeSecrets_AllowsDevOptIn(t *testing.T) {
	pickleKey, secret, err := loadRuntimeSecrets(func(k string) string {
		if k == "ALLOW_INSECURE_DEV_SECRETS" {
			return "true"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("expected dev opt-in to succeed, got %v", err)
	}
	if len(pickleKey) != 32 {
		t.Fatalf("expected 32-byte dev pickle key, got %d", len(pickleKey))
	}
	if secret != "" {
		t.Fatalf("expected empty secret in dev opt-in, got %q", secret)
	}
}

func TestCheckAuth_FailClosed(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/internal/sync", nil)

	srvNoSecret := &sidecarServer{secret: ""}
	if srvNoSecret.checkAuth(req) {
		t.Fatal("checkAuth must fail closed when server secret is empty")
	}

	srv := &sidecarServer{secret: "top-secret"}
	if srv.checkAuth(req) {
		t.Fatal("checkAuth must reject missing header")
	}

	req.Header.Set("X-Matrix-E2EE-Secret", "wrong-secret")
	if srv.checkAuth(req) {
		t.Fatal("checkAuth must reject wrong secret")
	}

	req.Header.Set("X-Matrix-E2EE-Secret", "top-secret")
	if !srv.checkAuth(req) {
		t.Fatal("checkAuth must accept matching secret")
	}
}

func TestRecordSyncRetryFailure_HoldsUntilCap(t *testing.T) {
	failures := make(map[id.EventID]int)
	ev := id.EventID("$enc1")

	for attempt := 1; attempt < maxSyncRetryAttempts; attempt++ {
		hold, count := recordSyncRetryFailure(failures, ev, true, maxSyncRetryAttempts)
		if !hold {
			t.Fatalf("attempt %d: expected hold=true", attempt)
		}
		if count != attempt {
			t.Fatalf("attempt %d: expected count=%d, got %d", attempt, attempt, count)
		}
	}

	hold, count := recordSyncRetryFailure(failures, ev, true, maxSyncRetryAttempts)
	if hold {
		t.Fatal("expected hold=false once maxSyncRetryAttempts is reached")
	}
	if count != maxSyncRetryAttempts {
		t.Fatalf("expected count=%d, got %d", maxSyncRetryAttempts, count)
	}
}

func TestRecordSyncRetryFailure_PermanentErrorDoesNotHold(t *testing.T) {
	failures := make(map[id.RoomID]int)
	room := id.RoomID("!forbidden:example")
	err403 := mautrix.HTTPError{Response: &http.Response{StatusCode: http.StatusForbidden}}
	if isRetryableMatrixErr(err403) {
		t.Fatal("403 Forbidden should not be retryable")
	}
	hold, _ := recordSyncRetryFailure(failures, room, isRetryableMatrixErr(err403), maxSyncRetryAttempts)
	if hold {
		t.Fatal("permanent 403 error must not hold sync cursor")
	}

	err502 := mautrix.HTTPError{Response: &http.Response{StatusCode: http.StatusBadGateway}}
	if !isRetryableMatrixErr(err502) {
		t.Fatal("502 Bad Gateway should be retryable")
	}
	err429 := mautrix.HTTPError{Response: &http.Response{StatusCode: http.StatusTooManyRequests}}
	if !isRetryableMatrixErr(err429) {
		t.Fatal("429 Too Many Requests should be retryable")
	}
	if !isRetryableMatrixErr(errors.New("connection reset")) {
		t.Fatal("network errors should be retryable")
	}
}

func TestBuildMessagePayload_MergesExtraContentSafely(t *testing.T) {
	payload := buildMessagePayload("  hello team  ", "$parent1", map[string]any{
		"org.glassreef.bot": true,
		"body":              "must-not-override",
		"msgtype":           "m.notice",
	})
	if payload["body"] != "hello team" {
		t.Fatalf("unexpected body: %v", payload["body"])
	}
	if payload["msgtype"] != "m.text" {
		t.Fatalf("unexpected msgtype: %v", payload["msgtype"])
	}
	if payload["org.glassreef.bot"] != true {
		t.Fatalf("expected org.glassreef.bot=true, got %v", payload["org.glassreef.bot"])
	}
	rel, ok := payload["m.relates_to"].(map[string]any)
	if !ok {
		t.Fatalf("expected m.relates_to map, got %T", payload["m.relates_to"])
	}
	inReply, ok := rel["m.in_reply_to"].(map[string]any)
	if !ok || inReply["event_id"] != "$parent1" {
		t.Fatalf("unexpected m.in_reply_to: %v", rel["m.in_reply_to"])
	}
}

func TestExtractPendingInvite(t *testing.T) {
	selfKey := "@chief_of_staff:matrix.glassreef.net"
	invited := &mautrix.SyncInvitedRoom{
		State: mautrix.SyncEventsList{
			Events: []*event.Event{
				{
					Type: event.StateRoomName,
					Content: event.Content{
						Raw: map[string]any{"name": "Joint Ops"},
					},
				},
				{
					Type: event.StateEncryption,
					Content: event.Content{
						Raw: map[string]any{"algorithm": "m.megolm.v1.aes-sha2"},
					},
				},
				{
					Type:     event.StateMember,
					Sender:   id.UserID("@alice:matrix.org"),
					StateKey: &selfKey,
				},
			},
		},
	}

	inv := extractPendingInvite(id.RoomID("!ops:matrix.glassreef.net"), invited, id.UserID(selfKey))
	if inv.RoomID != "!ops:matrix.glassreef.net" {
		t.Fatalf("unexpected room_id: %q", inv.RoomID)
	}
	if inv.RoomName != "Joint Ops" {
		t.Fatalf("unexpected room_name: %q", inv.RoomName)
	}
	if inv.Inviter != "@alice:matrix.org" {
		t.Fatalf("unexpected inviter: %q", inv.Inviter)
	}
	if !inv.IsEncrypted {
		t.Fatal("expected IsEncrypted=true")
	}
}

func TestDetectSenderIsBot(t *testing.T) {
	evFlag := &event.Event{
		Sender:  id.UserID("@chief_of_staff:matrix.glassreef.net"),
		Content: event.Content{Raw: map[string]any{"org.glassreef.bot": true}},
	}
	if !detectSenderIsBot(evFlag, &event.MessageEventContent{MsgType: event.MsgText}) {
		t.Fatal("expected org.glassreef.bot=true to mark sender as bot")
	}

	evHuman := &event.Event{
		Sender:  id.UserID("@alice:matrix.org"),
		Content: event.Content{Raw: map[string]any{}},
	}
	if detectSenderIsBot(evHuman, &event.MessageEventContent{MsgType: event.MsgText}) {
		t.Fatal("expected normal human sender not to be marked as bot")
	}
}
