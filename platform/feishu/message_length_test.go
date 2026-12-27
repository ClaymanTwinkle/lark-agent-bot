package feishu

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
)

func TestNewPlatform_MaxMessageLen(t *testing.T) {
	newWith := func(v any, card bool) (core.Platform, error) {
		opts := map[string]any{"app_id": "cli_x", "app_secret": "s", "enable_feishu_card": card}
		if v != nil {
			opts["max_message_len"] = v
		}
		return New(opts)
	}
	for _, c := range []struct {
		value any
		want  int
	}{{nil, defaultMaxMessageLen}, {int64(4000), 4000}, {float64(500), 500}, {int64(30000), 30000}} {
		for _, card := range []bool{true, false} {
			p, err := newWith(c.value, card)
			if err != nil {
				t.Fatalf("New() with %v error = %v", c.value, err)
			}
			l, ok := p.(core.MessageLengthLimiter)
			if !ok || l.MaxMessageLen() != c.want {
				t.Fatalf("with %v (card %v): limiter = %v, want %d", c.value, card, ok, c.want)
			}
		}
	}
	for _, v := range []any{int64(0), int64(-1), int64(499), int64(30001), 4000.5, "4000", true} {
		if _, err := newWith(v, true); err == nil || !strings.Contains(err.Error(), "max_message_len") {
			t.Fatalf("New() with %v error = %v, want an invalid max_message_len error", v, err)
		}
	}
	if got := (&Platform{}).MaxMessageLen(); got != defaultMaxMessageLen {
		t.Fatalf("zero Platform: MaxMessageLen() = %d, want %d", got, defaultMaxMessageLen)
	}
}

func TestSend_TooLongIsReportedToCore(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		msg     string
		tooLong bool
	}{
		{"content over the size limit", 230025, "The length of the message content reaches its limit.", true},
		{"card with too many elements", 230099, "Failed to create card content, ext=ErrCode: 11310; ErrMsg: element exceeds the limit; ", true},
		{"card with too many tables", 230099, "Failed to create card content, ext=ErrCode: 11310; ErrMsg: card table number over limit; ", false},
		{"other error", 230002, "Bot/User can NOT be out of the chat.", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "tenant_access_token") {
					writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "t"})
					return
				}
				paths = append(paths, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(t, w, map[string]any{"code": c.code, "msg": c.msg})
			}))
			defer srv.Close()
			plat, err := New(map[string]any{"app_id": "cli_" + strings.ReplaceAll(c.name, " ", "_"), "app_secret": "s", "domain": srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			p := plat.(interface {
				core.Platform
				core.StatusFooterSender
			})

			ctx := context.Background()
			for name, send := range map[string]func(rc replyContext) error{
				"Send":                 func(rc replyContext) error { return p.Send(ctx, rc, "**hi**") },
				"SendWithStatusFooter": func(rc replyContext) error { return p.SendWithStatusFooter(ctx, rc, "**hi**", "model") },
			} {
				for _, rc := range []replyContext{{chatID: "oc_chat"}, {chatID: "oc_chat", messageID: "om_1"}} {
					err := send(rc)
					if err == nil || !strings.Contains(err.Error(), c.msg) {
						t.Fatalf("%s to %+v: error = %v, want Feishu's message in it", name, rc, err)
					}
					if got := errors.Is(err, core.ErrMessageTooLong); got != c.tooLong {
						t.Errorf("%s to %+v: too long = %v, want %v (%v)", name, rc, got, c.tooLong, err)
					}
				}
			}
			if len(paths) != 4 {
				t.Errorf("requests = %v, want 4 without retries", paths)
			}
		})
	}
}
