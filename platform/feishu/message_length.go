package feishu

import (
	"fmt"
	"math"
	"strings"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
)

// Feishu takes at most 30 KB in a card or rich-text message and 150 KB in a
// text message. A Chinese character is 3 bytes, so 8000 of them are 24 KB and
// leave room for the card's own JSON.
const (
	defaultMaxMessageLen = 8000
	minMaxMessageLen     = 500
	maxMaxMessageLen     = 30000
)

const (
	codeMessageTooLong = 230025
	codeCardCreateFail = 230099
)

var _ core.MessageLengthLimiter = (*Platform)(nil)

// MaxMessageLen implements core.MessageLengthLimiter.
func (p *Platform) MaxMessageLen() int {
	if p.maxMessageLen > 0 {
		return p.maxMessageLen
	}
	return defaultMaxMessageLen
}

// parseMaxMessageLen reads max_message_len, how many characters of a reply go
// into one message.
func parseMaxMessageLen(name string, opts map[string]any) (int, error) {
	raw, ok := opts["max_message_len"]
	if !ok {
		return defaultMaxMessageLen, nil
	}
	invalid := fmt.Errorf("%s: invalid max_message_len %v: want a whole number from %d to %d", name, raw, minMaxMessageLen, maxMaxMessageLen)
	if f, isFloat := raw.(float64); isFloat && f != math.Trunc(f) {
		return 0, invalid
	}
	n, err := coerceMilliseconds(raw)
	if err != nil || n < minMaxMessageLen || n > maxMaxMessageLen {
		return 0, invalid
	}
	return int(n), nil
}

// messageAPIError turns a failed send response into an error, marked with
// core.ErrMessageTooLong when a shorter message would go through: the content
// is over the size limit, or the card has over 200 elements.
func (p *Platform) messageAPIError(op string, code int, msg string) error {
	err := fmt.Errorf("%s: %s failed code=%d msg=%s", p.tag(), op, code, msg)
	if code == codeMessageTooLong ||
		code == codeCardCreateFail && strings.Contains(strings.ToLower(msg), "element exceeds the limit") {
		return fmt.Errorf("%w: %w", err, core.ErrMessageTooLong)
	}
	return err
}
