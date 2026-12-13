package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestRecallNotification_SendsNewMessageWithoutQuotingDeletedTrigger(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"recall-token","expire":7200}`)
		case "/open-apis/im/v1/messages":
			requests++
			var body struct {
				ReceiveID string `json:"receive_id"`
				Content   string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.ReceiveID != "oc_original_chat" || r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Errorf("wrong cancellation receipt recipient: %+v", body)
			}
			if body.Content == "" {
				t.Error("empty cancellation receipt")
			}
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_receipt"}}`)
		default:
			t.Errorf("must not reply to the recalled message: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	p := &Platform{platformName: "feishu", threadIsolation: true,
		client: lark.NewClient("recall-test", "secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}
	var notifier core.MessageRecallNotifier = &interactivePlatform{p}
	err := notifier.NotifyMessageRecall(context.Background(), replyContext{
		chatID: "oc_original_chat", messageID: "om_deleted", sessionKey: "feishu:oc_original_chat:root:om_deleted",
	}, "Task cancelled")
	if err != nil || requests != 1 {
		t.Fatalf("recall notification: requests=%d, error=%v", requests, err)
	}
}

func TestRecallNotification_RepliesInThreadToTopicRootForFollowUp(t *testing.T) {
	replyRequests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"recall-token","expire":7200}`)
		case "/open-apis/im/v1/messages/om_root/reply":
			replyRequests++
			var body struct {
				Content       string `json:"content"`
				ReplyInThread *bool  `json:"reply_in_thread"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.ReplyInThread == nil || !*body.ReplyInThread {
				t.Errorf("reply_in_thread = %v, want true", body.ReplyInThread)
			}
			if body.Content == "" {
				t.Error("empty cancellation receipt")
			}
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_receipt"}}`)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := &Platform{platformName: "feishu", threadIsolation: true,
		client: lark.NewClient("recall-test", "secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}
	var notifier core.MessageRecallNotifier = &interactivePlatform{p}
	err := notifier.NotifyMessageRecall(context.Background(), replyContext{
		chatID: "oc_original_chat", messageID: "om_followup", sessionKey: "feishu:oc_original_chat:root:om_root",
	}, "Task cancelled")
	if err != nil || replyRequests != 1 {
		t.Fatalf("recall notification: replyRequests=%d, error=%v", replyRequests, err)
	}
}

func TestRecallNotification_FallsBackToChatWhenTopicRootWithdrawn(t *testing.T) {
	replyRequests := 0
	createRequests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"recall-token","expire":7200}`)
		case "/open-apis/im/v1/messages/om_root/reply":
			replyRequests++
			fmt.Fprint(w, `{"code":230011,"msg":"The message was withdrawn."}`)
		case "/open-apis/im/v1/messages":
			createRequests++
			var body struct {
				ReceiveID string `json:"receive_id"`
				Content   string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.ReceiveID != "oc_original_chat" || r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Errorf("wrong fallback recipient: %+v", body)
			}
			if body.Content == "" {
				t.Error("empty fallback receipt")
			}
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_receipt"}}`)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := &Platform{platformName: "feishu", threadIsolation: true,
		client: lark.NewClient("recall-test", "secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}
	var notifier core.MessageRecallNotifier = &interactivePlatform{p}
	rc := replyContext{
		chatID: "oc_original_chat", messageID: "om_followup_1", sessionKey: "feishu:oc_original_chat:root:om_root",
	}
	if err := notifier.NotifyMessageRecall(context.Background(), rc, "Task cancelled"); err != nil {
		t.Fatalf("first recall notification error = %v", err)
	}
	if replyRequests != 1 || createRequests != 1 {
		t.Fatalf("after first recall: replyRequests=%d, createRequests=%d, want 1 and 1", replyRequests, createRequests)
	}
	if !p.isMessageRecalled("om_root") {
		t.Fatal("withdrawn topic root was not marked recalled")
	}

	// Subsequent recall in the same topic skips the withdrawn root immediately.
	rc.messageID = "om_followup_2"
	if err := notifier.NotifyMessageRecall(context.Background(), rc, "Task cancelled"); err != nil {
		t.Fatalf("second recall notification error = %v", err)
	}
	if replyRequests != 1 || createRequests != 2 {
		t.Fatalf("after second recall: replyRequests=%d, createRequests=%d, want 1 and 2", replyRequests, createRequests)
	}
}

func TestRecallNotification_DoesNotFallbackWhenContextCancelled(t *testing.T) {
	createRequests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"recall-token","expire":7200}`)
		case "/open-apis/im/v1/messages":
			createRequests++
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_receipt"}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	p := &Platform{platformName: "feishu", threadIsolation: true,
		client: lark.NewClient("recall-test", "secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := p.NotifyMessageRecall(ctx, replyContext{
		chatID: "oc_original_chat", messageID: "om_followup", sessionKey: "feishu:oc_original_chat:root:om_root",
	}, "Task cancelled")
	if err == nil {
		t.Fatal("NotifyMessageRecall() with cancelled context returned nil, want error")
	}
	if createRequests != 0 {
		t.Fatalf("createRequests = %d, want 0 when context is cancelled", createRequests)
	}
}
