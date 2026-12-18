package feishu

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

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
)

// cotServer fakes the message_cot endpoints and records what was sent.
type cotServer struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	createBody map[string]any
	createURL  string
	puts       [][]cotEvent
	completes  []string
	deletes    []string
	// createReply, putReplies override the default success answers.
	createStatus int
	createReply  string
	putReplies   []string
}

func newCotServer(t *testing.T) *cotServer {
	s := &cotServer{t: t}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *cotServer) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"t-token","expire":7200}`)
	case r.URL.Path == cotPath && r.Method == http.MethodPost:
		s.createURL = r.URL.String()
		if err := json.NewDecoder(r.Body).Decode(&s.createBody); err != nil {
			s.t.Error(err)
		}
		if s.createReply != "" && !strings.HasPrefix(s.createReply, "{") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		if s.createStatus != 0 {
			w.WriteHeader(s.createStatus)
		}
		if s.createReply != "" {
			fmt.Fprint(w, s.createReply)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"cot_id":"cot1","message_id":"om_cot"}}`)
	case r.URL.Path == cotPath && r.Method == http.MethodPut:
		var body struct {
			CotID     string     `json:"cot_id"`
			MessageID string     `json:"message_id"`
			Events    []cotEvent `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Error(err)
		}
		if body.CotID != "cot1" || body.MessageID != "om_cot" {
			s.t.Errorf("append ids = %q/%q", body.CotID, body.MessageID)
		}
		if len(s.putReplies) > 0 {
			reply := s.putReplies[0]
			s.putReplies = s.putReplies[1:]
			if !strings.Contains(reply, `"code":0`) {
				fmt.Fprint(w, reply)
				return
			}
		}
		s.puts = append(s.puts, body.Events)
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	case strings.HasPrefix(r.URL.Path, cotPath+"/complete/"):
		_, _ = io.Copy(io.Discard, r.Body)
		s.completes = append(s.completes, r.URL.String())
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && r.Method == http.MethodDelete:
		s.deletes = append(s.deletes, strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"))
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *cotServer) platform() *Platform {
	return &Platform{platformName: "feishu", threadIsolation: true, appID: "cli_test", appSecret: "secret", domain: s.srv.URL,
		client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(s.srv.URL), lark.WithHttpClient(s.srv.Client()))}
}

// events returns all PUT events in order.
func (s *cotServer) events() []cotEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []cotEvent
	for _, put := range s.puts {
		out = append(out, put...)
	}
	return out
}

func eventContent(t *testing.T, ev cotEvent) map[string]string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal([]byte(ev.Content), &m); err != nil {
		t.Fatalf("event %s content %q: %v", ev.EventType, ev.Content, err)
	}
	return m
}

func TestStartProcessMessage_TopicReplyStaysInTopic(t *testing.T) {
	s := newCotServer(t)
	p := s.platform()
	_, err := p.StartProcessMessage(context.Background(), replyContext{
		chatID: "oc_chat", messageID: "om_followup", sessionKey: "feishu:oc_chat:root:om_root",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.createURL, "receive_id_type=chat_id") {
		t.Errorf("create url = %q, want receive_id_type=chat_id", s.createURL)
	}
	if s.createBody["receive_id"] != "oc_chat" || s.createBody["origin_message_id"] != "om_followup" || s.createBody["reply_in_thread"] != true {
		t.Errorf("create body = %#v", s.createBody)
	}
}

func TestStartProcessMessage_PlainChatHasNoThreadFlag(t *testing.T) {
	s := newCotServer(t)
	p := s.platform()
	if _, err := p.StartProcessMessage(context.Background(), replyContext{chatID: "oc_chat", messageID: "om_msg", sessionKey: "feishu:oc_chat:ou_user"}); err != nil {
		t.Fatal(err)
	}
	if s.createBody["origin_message_id"] != "om_msg" {
		t.Errorf("origin_message_id = %v", s.createBody["origin_message_id"])
	}
	if _, ok := s.createBody["reply_in_thread"]; ok {
		t.Errorf("reply_in_thread set outside a topic: %#v", s.createBody)
	}
}

func TestStartProcessMessage_RejectsNonChatReceiver(t *testing.T) {
	s := newCotServer(t)
	p := s.platform()
	if _, err := p.StartProcessMessage(context.Background(), replyContext{chatID: "ou_operator"}); err == nil {
		t.Fatal("want an error for an open_id receiver")
	}
	if s.createBody != nil {
		t.Fatal("no create call expected")
	}
}

func TestStartProcessMessage_MissingScopeIsUnavailable(t *testing.T) {
	s := newCotServer(t)
	s.createStatus = http.StatusBadRequest
	s.createReply = `{"code":99991672,"msg":"Access denied. One of the following scopes is required"}`
	_, err := s.platform().StartProcessMessage(context.Background(), replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if !errors.Is(err, core.ErrProcessMessageUnavailable) {
		t.Fatalf("err = %v, want ErrProcessMessageUnavailable", err)
	}
}

func TestStartProcessMessage_MissingEndpointIsUnavailable(t *testing.T) {
	s := newCotServer(t)
	s.createStatus = http.StatusNotFound
	s.createReply = `404 page not found`
	_, err := s.platform().StartProcessMessage(context.Background(), replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if !errors.Is(err, core.ErrProcessMessageUnavailable) {
		t.Fatalf("err = %v, want ErrProcessMessageUnavailable", err)
	}
}

func TestStartProcessMessage_OtherErrorIsNotUnavailable(t *testing.T) {
	s := newCotServer(t)
	s.createStatus = http.StatusBadRequest
	s.createReply = `{"code":10002,"msg":"Bot/User can NOT be out of the chat"}`
	_, err := s.platform().StartProcessMessage(context.Background(), replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err == nil || errors.Is(err, core.ErrProcessMessageUnavailable) {
		t.Fatalf("err = %v, want a plain error", err)
	}
}

func TestCotMessage_EventsFollowAGUIShape(t *testing.T) {
	s := newCotServer(t)
	p := s.platform()
	ctx := context.Background()
	m, err := p.StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg", sessionKey: "feishu:oc_chat:ou_user"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Append(ctx, []core.ProcessStep{
		{Kind: core.ProcessStepParagraph, ID: "p1", Text: "Look first."},
		{Kind: core.ProcessStepToolCall, ID: "t2", ToolName: "Bash", ToolInput: "git status"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Append(ctx, []core.ProcessStep{
		{Kind: core.ProcessStepToolResult, ID: "t2", ToolName: "Bash", Text: "line1\nline2"},
		{Kind: core.ProcessStepToolCall, ID: "t3", ToolName: "Grep", ToolInput: "foo"},
		{Kind: core.ProcessStepToolResult, ID: "t3", ToolName: "Grep", Text: "3 matches"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Finish(ctx, false); err != nil {
		t.Fatal(err)
	}

	evs := s.events()
	var types []string
	for _, ev := range evs {
		types = append(types, ev.EventType)
	}
	want := []string{
		"RUN_STARTED", "REASONING_START",
		"REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT", "REASONING_MESSAGE_END",
		"TOOL_CALL_START", "TOOL_CALL_END",
		"TOOL_CALL_RESULT",
		"TOOL_CALL_START", "TOOL_CALL_END", "TOOL_CALL_RESULT",
		"REASONING_END", "RUN_FINISHED",
	}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("events =\n%v\nwant\n%v", types, want)
	}
	if c := eventContent(t, evs[1]); c["messageId"] != "p1" {
		t.Errorf("REASONING_START = %v, want the first paragraph's id", c)
	}
	call := eventContent(t, evs[5])
	if call["toolCallId"] != "t2" || call["parentMessageId"] != "p1" || call["icon"] != "bash" || !strings.Contains(call["title"], "git status") {
		t.Errorf("TOOL_CALL_START = %v", call)
	}
	var codeBody, textBody map[string]string
	_ = json.Unmarshal([]byte(eventContent(t, evs[7])["content"]), &codeBody)
	_ = json.Unmarshal([]byte(eventContent(t, evs[10])["content"]), &textBody)
	if codeBody["type"] != "code" || codeBody["code"] != "line1\nline2" {
		t.Errorf("multi-line result = %v, want code", codeBody)
	}
	if textBody["type"] != "text" || textBody["text"] != "3 matches" {
		t.Errorf("one-line result = %v, want text", textBody)
	}
	if c := eventContent(t, evs[11]); c["messageId"] != "p1" {
		t.Errorf("REASONING_END = %v", c)
	}
	if c := eventContent(t, evs[12]); c["status"] != "done" || c["runId"] != "om_cot" {
		t.Errorf("RUN_FINISHED = %v", c)
	}
	if len(s.completes) != 0 {
		t.Errorf("complete called on a normal finish: %v", s.completes)
	}
}

func TestCotMessage_ToolFirstOpensReasoningWithOwnID(t *testing.T) {
	s := newCotServer(t)
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Append(ctx, []core.ProcessStep{{Kind: core.ProcessStepToolCall, ID: "t1", ToolName: "Read", ToolInput: "a.go"}}); err != nil {
		t.Fatal(err)
	}
	evs := s.events()
	if c := eventContent(t, evs[1]); c["messageId"] != "r-om_cot" {
		t.Errorf("REASONING_START = %v", c)
	}
	if c := eventContent(t, evs[2]); c["parentMessageId"] != "" {
		t.Errorf("tool call without a paragraph has parent %q", c["parentMessageId"])
	}
}

func TestCotMessage_SplitsLargeAppends(t *testing.T) {
	s := newCotServer(t)
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	var steps []core.ProcessStep
	for i := range 30 { // 30 calls × 2 events + 2 opening events = 62
		steps = append(steps, core.ProcessStep{Kind: core.ProcessStepToolCall, ID: fmt.Sprintf("t%d", i), ToolName: "Read", ToolInput: "f"})
	}
	if err := m.Append(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if len(s.puts) != 2 || len(s.puts[0]) != cotEventsPerCall || len(s.puts[1]) != 12 {
		t.Fatalf("puts = %d (%d, ...), want 50 + 12", len(s.puts), len(s.puts[0]))
	}
}

func TestCotMessage_FailedFinishUsesComplete(t *testing.T) {
	s := newCotServer(t)
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Finish(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(s.completes) != 1 || !strings.HasPrefix(s.completes[0], cotPath+"/complete/cot1?") ||
		!strings.Contains(s.completes[0], "reason=error") || !strings.Contains(s.completes[0], "message_id=om_cot") {
		t.Fatalf("completes = %v", s.completes)
	}
}

func TestCotMessage_DeleteRemovesMessage(t *testing.T) {
	s := newCotServer(t)
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if len(s.deletes) != 1 || s.deletes[0] != "om_cot" {
		t.Fatalf("deletes = %v", s.deletes)
	}
}

func TestCotMessage_RateLimitedAppendIsRetried(t *testing.T) {
	oldDelay := cotRateLimitDelay
	cotRateLimitDelay = time.Millisecond
	t.Cleanup(func() { cotRateLimitDelay = oldDelay })

	s := newCotServer(t)
	s.putReplies = []string{`{"code":99991400,"msg":"request trigger frequency limit"}`}
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Append(ctx, []core.ProcessStep{{Kind: core.ProcessStepParagraph, ID: "p1", Text: "x"}}); err != nil {
		t.Fatalf("append after one rate limit: %v", err)
	}
	if len(s.puts) != 1 {
		t.Fatalf("puts = %d, want 1 applied", len(s.puts))
	}
}

func TestCotMessage_OtherAppendErrorIsReturned(t *testing.T) {
	s := newCotServer(t)
	s.putReplies = []string{`{"code":230001,"msg":"invalid event"}`}
	ctx := context.Background()
	m, err := s.platform().StartProcessMessage(ctx, replyContext{chatID: "oc_chat", messageID: "om_msg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Append(ctx, []core.ProcessStep{{Kind: core.ProcessStepParagraph, ID: "p1", Text: "x"}}); err == nil {
		t.Fatal("want the append error")
	}
}

func TestCotToolTitleAndIcon(t *testing.T) {
	if got := cotToolTitle("Bash", "git status"); !strings.Contains(got, "git status") {
		t.Errorf("title = %q", got)
	}
	long := cotToolTitle("Bash", strings.Repeat("x", 200))
	if n := len([]rune(long)); n > cotTitleMaxRunes {
		t.Errorf("title length = %d, want <= %d", n, cotTitleMaxRunes)
	}
	for name, want := range map[string]string{
		"Bash": "bash", "exec_command": "bash", "Edit": "write", "apply_patch": "write",
		"Read": "read", "Grep": "search", "WebFetch": "search", "TodoWrite": "task", "Task": "task", "mcp__x": "default",
	} {
		if got := cotToolIcon(name); got != want {
			t.Errorf("icon(%s) = %q, want %q", name, got, want)
		}
	}
}
