package core

import (
	"errors"
	"log/slog"
	"unicode/utf8"
)

// defaultMaxMessageLen is how many characters of a reply go into one message
// on platforms without a MessageLengthLimiter.
const defaultMaxMessageLen = 4000

// minResplitLen is the shortest length sendInChunks splits a rejected chunk
// to; a platform that refuses even that has another problem than length.
const minResplitLen = 250

func maxMessageLen(p Platform) int {
	if l, ok := p.(MessageLengthLimiter); ok {
		if n := l.MaxMessageLen(); n > 0 {
			return n
		}
	}
	return defaultMaxMessageLen
}

// sendInChunks splits text to p's message length and hands the chunks to send
// in order, telling it which one is the last. Platforms may measure messages
// in another way than characters, so a chunk refused with ErrMessageTooLong is
// split in half and sent again. Any other error ends the sending.
func sendInChunks(p Platform, text string, send func(chunk string, last bool) error) error {
	chunks := SplitMessageCodeFenceAware(text, maxMessageLen(p))
	for len(chunks) > 0 {
		chunk := chunks[0]
		err := send(chunk, len(chunks) == 1)
		if errors.Is(err, ErrMessageTooLong) {
			if half := (utf8.RuneCountInString(chunk) + 1) / 2; half >= minResplitLen {
				slog.Warn("message too long for the platform, splitting it further",
					"platform", p.Name(), "chars", utf8.RuneCountInString(chunk), "new_limit", half)
				chunks = append(SplitMessageCodeFenceAware(chunk, half), chunks[1:]...)
				continue
			}
		}
		if err != nil {
			return err
		}
		chunks = chunks[1:]
	}
	return nil
}
