package core

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// stubLimitPlatform sets its own message length and, like Feishu, measures
// messages in bytes when it takes or refuses them.
type stubLimitPlatform struct {
	stubPlatformEngine
	maxLen   int
	maxBytes int // 0 = takes everything
	refused  int
}

func (p *stubLimitPlatform) MaxMessageLen() int { return p.maxLen }

func (p *stubLimitPlatform) Send(ctx context.Context, rctx any, content string) error {
	if p.maxBytes > 0 && len(content) > p.maxBytes {
		p.refused++
		return fmt.Errorf("stub: send: %w", ErrMessageTooLong)
	}
	return p.stubPlatformEngine.Send(ctx, rctx, content)
}

func (p *stubLimitPlatform) Reply(ctx context.Context, rctx any, content string) error {
	return p.Send(ctx, rctx, content)
}

func TestMaxMessageLen(t *testing.T) {
	if got := maxMessageLen(&stubPlatformEngine{n: "plain"}); got != defaultMaxMessageLen {
		t.Errorf("platform without a limit: %d, want %d", got, defaultMaxMessageLen)
	}
	if got := maxMessageLen(&stubLimitPlatform{maxLen: 8000}); got != 8000 {
		t.Errorf("platform with a limit: %d, want 8000", got)
	}
	if got := maxMessageLen(&stubLimitPlatform{}); got != defaultMaxMessageLen {
		t.Errorf("platform with limit 0: %d, want %d", got, defaultMaxMessageLen)
	}
}

func TestReplyLengthFollowsPlatformLimit(t *testing.T) {
	reply := strings.TrimSuffix(strings.Repeat(strings.Repeat("字", 99)+"\n", 60), "\n") // 5999 chars, 17939 bytes
	for _, c := range []struct {
		name        string
		p           *stubLimitPlatform
		wantSent    int
		wantRefused int
	}{
		{"fits the platform's limit", &stubLimitPlatform{maxLen: 8000}, 1, 0},
		{"over the platform's limit", &stubLimitPlatform{maxLen: 3000}, 2, 0},
		{"refused as too long, then split", &stubLimitPlatform{maxLen: 8000, maxBytes: 10000}, 2, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.p.n = "limited"
			agent := &cujAgent{nextSessionEvents: []Event{{Type: EventResult, Content: reply, Done: true}}}
			e := NewEngine("test", agent, []Platform{c.p}, cujTempDir(t)+"/sessions.json", LangEnglish)
			stopAtCleanup(t, e)
			e.ReceiveMessage(c.p, &Message{
				SessionKey: "limited:u", Platform: "limited", MessageID: "m1",
				UserID: "u", UserName: "u", Content: "hi", ReplyCtx: "ctx",
			})

			deadline := time.Now().Add(5 * time.Second)
			for strings.Join(c.p.getSent(), "\n") != reply {
				if time.Now().After(deadline) {
					t.Fatalf("reply did not arrive whole: %d messages", len(c.p.getSent()))
				}
				time.Sleep(5 * time.Millisecond)
			}
			if got := len(c.p.getSent()); got != c.wantSent || c.p.refused != c.wantRefused {
				t.Fatalf("sent %d messages with %d refused, want %d and %d", got, c.p.refused, c.wantSent, c.wantRefused)
			}
		})
	}
}

func TestSendInChunks_StopsAtOtherErrorsAndHopelessLengths(t *testing.T) {
	text := strings.Repeat("a", 7000)
	other := errors.New("no permission")
	calls := 0
	err := sendInChunks(&stubPlatformEngine{n: "x"}, text, func(string, bool) error { calls++; return other })
	if !errors.Is(err, other) || calls != 1 {
		t.Errorf("other error: err = %v after %d calls, want it after 1", err, calls)
	}

	calls = 0
	err = sendInChunks(&stubPlatformEngine{n: "x"}, text, func(string, bool) error { calls++; return ErrMessageTooLong })
	if !errors.Is(err, ErrMessageTooLong) || calls > 10 {
		t.Errorf("always too long: err = %v after %d calls, want it to give up soon", err, calls)
	}
}

// stubTooLongFooterPlatform refuses long messages with a footer.
type stubTooLongFooterPlatform struct {
	stubFooterSendingPlatform
}

func (p *stubTooLongFooterPlatform) SendWithStatusFooter(ctx context.Context, rctx any, content, footer string) error {
	if len(content) > 2000 {
		return ErrMessageTooLong
	}
	return p.stubFooterSendingPlatform.SendWithStatusFooter(ctx, rctx, content, footer)
}

func TestSendChunksWithStatusFooter_ResplitKeepsFooterOnLastChunk(t *testing.T) {
	p := &stubTooLongFooterPlatform{stubFooterSendingPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	body := strings.Repeat("a", 1500) + "\n" + strings.Repeat("b", 1500)
	ok := sendChunksWithStatusFooter(context.Background(), p, "ctx", body, "model", func(pl Platform, rctx any, content string) error {
		return pl.Send(context.Background(), rctx, content)
	})
	if !ok {
		t.Fatal("expected success")
	}
	if got := p.getSent(); !reflect.DeepEqual(got, []string{strings.Repeat("a", 1500)}) {
		t.Errorf("chunks without footer = %d, want the first half only", len(got))
	}
	if want := []string{strings.Repeat("b", 1500) + "|FOOTER|model"}; !reflect.DeepEqual(p.footerCalls, want) {
		t.Errorf("chunks with footer = %d, want the second half only", len(p.footerCalls))
	}
}

func TestSplitMessageCodeFenceAware_Structure(t *testing.T) {
	for _, c := range []struct {
		name   string
		text   string
		maxLen int
		want   []string
	}{
		{
			"table rows get their header again",
			"| a | b |\n|---|---|\n| 1 | 2 |\n| 3 | 4 |\n| 5 | 6 |\nend", 45,
			[]string{"| a | b |\n|---|---|\n| 1 | 2 |\n| 3 | 4 |", "| a | b |\n|---|---|\n| 5 | 6 |\nend"},
		},
		{
			"table without outer pipes",
			"a | b\n--- | ---\n1 | 2\n3 | 4\n5 | 6", 32,
			[]string{"a | b\n--- | ---\n1 | 2\n3 | 4", "a | b\n--- | ---\n5 | 6"},
		},
		{
			"header moves along with its first row",
			"some text before\n| a | b |\n|---|---|\n| 1 | 2 |", 42,
			[]string{"some text before", "| a | b |\n|---|---|\n| 1 | 2 |"},
		},
		{
			"text after a table gets no header",
			"| a | b |\n|---|---|\n| 1 | 2 |\ntext after the table", 45,
			[]string{"| a | b |\n|---|---|\n| 1 | 2 |", "text after the table"},
		},
		{
			"pipes that are no table",
			"a | b\nc | d\ne | f\ng | h", 12,
			[]string{"a | b\nc | d", "e | f\ng | h"},
		},
		{
			"table inside a code block is code",
			"```\n| a | b |\n|---|---|\n| 1 | 2 |\n| 3 | 4 |\n```", 40,
			[]string{"```\n| a | b |\n|---|---|\n| 1 | 2 |\n```", "```\n| 3 | 4 |\n```"},
		},
		{
			"code block opener moves along with its first line",
			"some text before\n```go\nfmt.Println(1)\n```", 32,
			[]string{"some text before", "```go\nfmt.Println(1)\n```"},
		},
		{
			"closing fence stays with its block",
			"```\n12345678901\n```\nafter", 20,
			[]string{"```\n12345678901\n```", "after"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := SplitMessageCodeFenceAware(c.text, c.maxLen); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

// Whatever the text, chunks keep to the limit, lose nothing and stay readable
// on their own.
func TestSplitMessageCodeFenceAware_RandomDocuments(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for doc := 0; doc < 2000; doc++ {
		var lines []string
		id := 0
		mark := func() string { id++; return fmt.Sprintf("<%d>", id) }
		headers := map[string]bool{}
		for block := 0; block < 1+rng.Intn(8); block++ {
			rows := rng.Intn(12)
			switch rng.Intn(3) {
			case 0:
				for i := 0; i <= rows; i++ {
					lines = append(lines, mark()+strings.Repeat("字", rng.Intn(150)))
				}
			case 1:
				lines = append(lines, "```go")
				for i := 0; i <= rows; i++ {
					lines = append(lines, mark()+strings.Repeat("x", rng.Intn(150)))
				}
				lines = append(lines, "```")
			case 2:
				h := mark()
				headers[h] = true
				lines = append(lines, "", "| "+h+" | b |", "|---|:-:|")
				for i := 0; i <= rows; i++ {
					lines = append(lines, "| "+mark()+" | "+strings.Repeat("y", rng.Intn(25))+" |")
				}
				lines = append(lines, "")
			}
		}
		text := strings.Join(lines, "\n")
		maxLen := 90 + rng.Intn(400)
		chunks := SplitMessageCodeFenceAware(text, maxLen)
		all := strings.Join(chunks, "\n")

		for i, chunk := range chunks {
			if n := utf8.RuneCountInString(chunk); n > maxLen {
				t.Fatalf("doc %d chunk %d: %d chars over the limit of %d", doc, i, n, maxLen)
			}
			if strings.Count(chunk, "```")%2 != 0 {
				t.Fatalf("doc %d chunk %d: unbalanced code fences:\n%s", doc, i, chunk)
			}
			if first := strings.SplitN(chunk, "\n", 2)[0]; strings.HasPrefix(first, "| ") {
				if h := strings.Fields(first)[1]; !headers[h] {
					t.Fatalf("doc %d chunk %d starts with a table row without its header:\n%s", doc, i, chunk)
				}
			}
		}
		pos := 0
		for n := 1; n <= id; n++ {
			m := fmt.Sprintf("<%d>", n)
			count := strings.Count(all, m)
			if count != 1 && !(headers[m] && count > 1) {
				t.Fatalf("doc %d: %s appears %d times (maxLen %d)", doc, m, count, maxLen)
			}
			at := strings.Index(all, m)
			if at < pos {
				t.Fatalf("doc %d: %s is out of order", doc, m)
			}
			pos = at
		}
		for _, r := range []string{"字", "x", "y"} {
			if got, want := strings.Count(all, r), strings.Count(text, r); got != want {
				t.Fatalf("doc %d: %d of %q left, want %d", doc, got, r, want)
			}
		}
	}
}
