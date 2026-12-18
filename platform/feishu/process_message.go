package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
)

// Process messages use Feishu's message_cot API (not in the public docs yet;
// the official Python and Java SDKs carry its model). A message is created
// empty, fed AG-UI events (event_type + JSON content, at most 50 per PUT),
// and ends with RUN_FINISHED, or with the complete call when the run went
// wrong. Feishu draws it as one bubble that folds into a single line when it
// ends and opens onto the process: paragraphs, each followed by its tool
// calls. Clients older than PC 7.70 / mobile 7.74 see a plain line instead.
const (
	cotPath          = "/open-apis/im/v1/message_cot"
	cotEventsPerCall = 50
	// cotTitleMaxRunes bounds a tool call's title: Feishu draws only the
	// title of a call, so what it did goes there.
	cotTitleMaxRunes = 80
)

// Feishu codes for message_cot calls.
const (
	feishuCodeAppScopeMissing  = 99991672
	feishuCodeUserScopeMissing = 99991679
	feishuCodeRateLimited      = 99991400
)

var (
	cotRateLimitRetries = 2
	cotRateLimitDelay   = time.Second
)

// errCotRateLimited marks a call Feishu refused for its rate limit; the call
// was not applied, so it may be made again.
var errCotRateLimited = errors.New("message_cot rate limited")

// StartProcessMessage implements core.ProcessMessageSender: it creates an
// empty message_cot where the turn's replies go, under the message that
// started the turn and inside its topic when replies stay in topics.
func (p *Platform) StartProcessMessage(ctx context.Context, rctx any) (core.ProcessMessage, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("%s: start process message: invalid reply context type %T", p.tag(), rctx)
	}
	// message_cot takes only chat_id; menu events may carry an open_id.
	if !strings.HasPrefix(rc.chatID, "oc_") {
		return nil, fmt.Errorf("%s: start process message: no chat id", p.tag())
	}
	body := map[string]any{"receive_id": rc.chatID}
	if t := p.replyTarget(rc); t.replyTo != "" {
		body["origin_message_id"] = t.replyTo
		if t.inThread {
			body["reply_in_thread"] = true
		}
	}
	var out struct {
		CotID     string `json:"cot_id"`
		MessageID string `json:"message_id"`
	}
	// No retry beyond a refused token or rate limit: a create that went
	// through without an answer would leave a second message spinning.
	if err := p.cotCall(ctx, "create process message", http.MethodPost, cotPath+"?receive_id_type=chat_id", body, &out); err != nil {
		return nil, err
	}
	if out.CotID == "" || out.MessageID == "" {
		return nil, fmt.Errorf("%s: create process message: no cot_id / message_id in response", p.tag())
	}
	slog.Debug(p.tag()+": process message created", "cot_id", out.CotID, "message_id", out.MessageID)
	return &cotMessage{p: p, cotID: out.CotID, messageID: out.MessageID, threadID: rc.sessionKey}, nil
}

// cotMessage is one turn's message_cot. core calls its methods one at a
// time; mu guards against misuse anyway.
type cotMessage struct {
	p         *Platform
	cotID     string
	messageID string
	threadID  string

	mu            sync.Mutex
	started       bool   // RUN_STARTED and REASONING_START went out
	reasoningID   string // the id REASONING_START opened
	lastParagraph string // the paragraph later tool calls hang under
}

func (m *cotMessage) Append(ctx context.Context, steps []core.ProcessStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var events []cotEvent
	events = m.openLocked(events, steps)
	for _, s := range steps {
		events = append(events, m.stepEventsLocked(s)...)
	}
	return m.send(ctx, events)
}

func (m *cotMessage) Finish(ctx context.Context, failed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if failed {
		q := url.Values{"message_id": {m.messageID}, "reason": {"error"}}
		return m.p.cotCall(ctx, "complete process message", http.MethodPost,
			cotPath+"/complete/"+url.PathEscape(m.cotID)+"?"+q.Encode(), nil, nil)
	}
	events := m.openLocked(nil, nil)
	events = append(events,
		newCotEvent("REASONING_END", map[string]string{"messageId": m.reasoningID}),
		newCotEvent("RUN_FINISHED", map[string]string{"threadId": m.threadID, "runId": m.messageID, "status": "done"}),
	)
	return m.send(ctx, events)
}

func (m *cotMessage) Delete(ctx context.Context) error {
	req := larkim.NewDeleteMessageReqBuilder().MessageId(m.messageID).Build()
	return m.p.withFreshTenantAccessTokenRetry(ctx, "delete process message", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		resp, err := client.Im.Message.Delete(ctx, req, options...)
		if err != nil {
			return fmt.Errorf("%s: delete process message: %w", m.p.tag(), err)
		}
		if !resp.Success() {
			return fmt.Errorf("%s: delete process message code=%d msg=%s", m.p.tag(), resp.Code, resp.Msg)
		}
		return nil
	})
}

// openLocked prepends the run's opening events the first time anything is
// sent. The reasoning block opens with the first paragraph's id, as Feishu's
// own agents do.
func (m *cotMessage) openLocked(events []cotEvent, steps []core.ProcessStep) []cotEvent {
	if m.started {
		return events
	}
	m.started = true
	m.reasoningID = "r-" + m.messageID
	if len(steps) > 0 && steps[0].Kind == core.ProcessStepParagraph {
		m.reasoningID = steps[0].ID
	}
	return append(events,
		newCotEvent("RUN_STARTED", map[string]string{"threadId": m.threadID, "runId": m.messageID}),
		newCotEvent("REASONING_START", map[string]string{"messageId": m.reasoningID}),
	)
}

func (m *cotMessage) stepEventsLocked(s core.ProcessStep) []cotEvent {
	switch s.Kind {
	case core.ProcessStepParagraph:
		m.lastParagraph = s.ID
		return []cotEvent{
			newCotEvent("REASONING_MESSAGE_START", map[string]string{"messageId": s.ID, "role": "reasoning"}),
			newCotEvent("REASONING_MESSAGE_CONTENT", map[string]string{"messageId": s.ID, "delta": s.Text}),
			newCotEvent("REASONING_MESSAGE_END", map[string]string{"messageId": s.ID}),
		}
	case core.ProcessStepToolCall:
		start := map[string]string{
			"toolCallId":   s.ID,
			"toolCallName": s.ToolName,
			"title":        cotToolTitle(s.ToolName, s.ToolInput),
			"icon":         cotToolIcon(s.ToolName),
		}
		if m.lastParagraph != "" {
			start["parentMessageId"] = m.lastParagraph
		}
		return []cotEvent{
			newCotEvent("TOOL_CALL_START", start),
			newCotEvent("TOOL_CALL_END", map[string]string{"toolCallId": s.ID}),
		}
	case core.ProcessStepToolResult:
		// The result's content is itself JSON: multi-line output as code,
		// anything else as a line of text.
		body := map[string]string{"type": "text", "text": s.Text}
		if strings.Contains(s.Text, "\n") {
			body = map[string]string{"type": "code", "code": s.Text}
		}
		content, _ := json.Marshal(body)
		return []cotEvent{newCotEvent("TOOL_CALL_RESULT", map[string]string{
			"messageId":  "tr-" + s.ID,
			"toolCallId": s.ID,
			"role":       "tool",
			"content":    string(content),
		})}
	}
	return nil
}

// send PUTs events in order, cotEventsPerCall at a time.
func (m *cotMessage) send(ctx context.Context, events []cotEvent) error {
	for len(events) > 0 {
		n := min(cotEventsPerCall, len(events))
		body := map[string]any{"cot_id": m.cotID, "message_id": m.messageID, "events": events[:n]}
		if err := m.p.cotCall(ctx, "append process message", http.MethodPut, cotPath, body, nil); err != nil {
			return err
		}
		events = events[n:]
	}
	return nil
}

type cotEvent struct {
	EventType string `json:"event_type"`
	Content   string `json:"content"` // the event's JSON
	Timestamp int64  `json:"timestamp"`
}

func newCotEvent(eventType string, content any) cotEvent {
	b, _ := json.Marshal(content)
	return cotEvent{EventType: eventType, Content: string(b), Timestamp: time.Now().UnixMilli()}
}

// cotToolTitle is "<tool>: <what it worked on>", from the same display rules
// as the rich card's tool rows.
func cotToolTitle(name, input string) string {
	d := buildToolDisplay(name, input)
	title := d.Title
	if detail := strings.Join(strings.Fields(d.Detail), " "); detail != "" {
		title += ": " + detail
	}
	if utf8.RuneCountInString(title) > cotTitleMaxRunes {
		title = string([]rune(title)[:cotTitleMaxRunes-1]) + "…"
	}
	return title
}

// cotToolIcon picks one of the icons message_cot knows for a tool.
func cotToolIcon(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "task") || strings.Contains(n, "todo") || strings.Contains(n, "agent"):
		return "task"
	case strings.Contains(n, "bash") || strings.Contains(n, "shell") || strings.Contains(n, "command") || strings.Contains(n, "exec"):
		return "bash"
	case strings.Contains(n, "write") || strings.Contains(n, "edit") || strings.Contains(n, "patch"):
		return "write"
	case strings.Contains(n, "read") || strings.Contains(n, "notebook"):
		return "read"
	case strings.Contains(n, "grep") || strings.Contains(n, "glob") || strings.Contains(n, "search") || strings.Contains(n, "fetch"):
		return "search"
	}
	return "default"
}

// cotCall makes one message_cot call and decodes its data into out (when
// not nil). A missing permission or a missing endpoint wraps
// core.ErrProcessMessageUnavailable; a rate limit is waited out a few times.
func (p *Platform) cotCall(ctx context.Context, op, method, path string, body, out any) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = p.cotCallOnce(ctx, op, method, path, body, out)
		if !errors.Is(err, errCotRateLimited) || attempt >= cotRateLimitRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(cotRateLimitDelay * time.Duration(attempt+1)):
		}
	}
}

func (p *Platform) cotCallOnce(ctx context.Context, op, method, path string, body, out any) error {
	var apiResp *larkcore.ApiResp
	if err := p.withFreshTenantAccessTokenRetry(ctx, op, func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		var err error
		switch method {
		case http.MethodPost:
			apiResp, err = client.Post(ctx, path, body, larkcore.AccessTokenTypeTenant, options...)
		case http.MethodPut:
			apiResp, err = client.Put(ctx, path, body, larkcore.AccessTokenTypeTenant, options...)
		default:
			err = fmt.Errorf("unsupported method %s", method)
		}
		if err != nil {
			return err
		}
		// Let a refused token reach the refresh above.
		if code := feishuResponseCode(apiResp); code == 99991663 || code == 99991661 {
			return fmt.Errorf("code=%d invalid access token", code)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("%s: %s: %w", p.tag(), op, err)
	}
	if apiResp == nil {
		return fmt.Errorf("%s: %s: empty response", p.tag(), op)
	}
	var resp struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if jerr := json.Unmarshal(apiResp.RawBody, &resp); jerr != nil {
		if apiResp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%s: %s: HTTP 404: %w", p.tag(), op, core.ErrProcessMessageUnavailable)
		}
		return fmt.Errorf("%s: %s: HTTP %d, unreadable response: %w", p.tag(), op, apiResp.StatusCode, jerr)
	}
	switch resp.Code {
	case 0:
	case feishuCodeAppScopeMissing, feishuCodeUserScopeMissing:
		return fmt.Errorf("%s: %s: code=%d msg=%s: %w", p.tag(), op, resp.Code, resp.Msg, core.ErrProcessMessageUnavailable)
	case feishuCodeRateLimited:
		return fmt.Errorf("%s: %s: code=%d: %w", p.tag(), op, resp.Code, errCotRateLimited)
	default:
		return fmt.Errorf("%s: %s: code=%d msg=%s", p.tag(), op, resp.Code, resp.Msg)
	}
	if apiResp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s: HTTP status %d", p.tag(), op, apiResp.StatusCode)
	}
	if out != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, out); err != nil {
			return fmt.Errorf("%s: %s: parse data: %w", p.tag(), op, err)
		}
	}
	return nil
}

func feishuResponseCode(apiResp *larkcore.ApiResp) int {
	if apiResp == nil {
		return 0
	}
	var resp struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(apiResp.RawBody, &resp)
	return resp.Code
}
