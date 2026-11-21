package ssepacer

import (
	"unicode"
	"unicode/utf8"
)

const (
	// wordCharsPerToken maps contiguous ASCII word runs to tokens:
	// 1..6 chars = 1 token, 7..12 = 2 tokens, etc.
	// Tracking run length across chunks guarantees split-invariance:
	// "hel"+"lo" and "hello" both count as 1 token.
	wordCharsPerToken = 6

	// punctCharsPerToken maps contiguous ASCII punctuation runs to tokens:
	// 1..2 chars = 1 token, 3..4 = 2 tokens, etc.
	punctCharsPerToken = 2

	// wsCharsPerToken charges only long whitespace runs (4+ spaces/tabs/newlines)
	// so single word-separating spaces add 0 tokens.
	wsCharsPerToken = 4
)

// StreamTokenCounter is a stateful, zero-cold-start, split-invariant lexical
// token counter. Feeding the same logical text in any chunking split yields
// the exact same cumulative token count.
type StreamTokenCounter struct {
	wordLen   int
	punctLen  int
	wsLen     int
	total     int
	utf8Buf   [utf8.UTFMax]byte
	utf8Count int
}

// Count feeds the next text fragment and returns the incremental token delta.
func (c *StreamTokenCounter) Count(text string) int {
	if text == "" {
		return 0
	}
	before := c.total
	i := 0
	if c.utf8Count > 0 {
		for i < len(text) && c.utf8Count < utf8.UTFMax {
			c.utf8Buf[c.utf8Count] = text[i]
			c.utf8Count++
			i++
			if utf8.FullRune(c.utf8Buf[:c.utf8Count]) {
				r, size := utf8.DecodeRune(c.utf8Buf[:c.utf8Count])
				c.consumeRune(r)
				if size < c.utf8Count {
					copy(c.utf8Buf[:], c.utf8Buf[size:c.utf8Count])
				}
				c.utf8Count -= size
				if c.utf8Count == 0 {
					break
				}
			}
		}
	}
	for i < len(text) {
		if text[i] < utf8.RuneSelf {
			c.consumeRune(rune(text[i]))
			i++
			continue
		}
		if !utf8.FullRuneInString(text[i:]) {
			rem := len(text) - i
			if rem > utf8.UTFMax {
				rem = utf8.UTFMax
			}
			copy(c.utf8Buf[:rem], text[i:i+rem])
			c.utf8Count = rem
			break
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		c.consumeRune(r)
		i += size
	}
	return c.total - before
}

// Total returns the cumulative token count observed across all fragments.
func (c *StreamTokenCounter) Total() int {
	return c.total
}

// Reset clears the counter state.
func (c *StreamTokenCounter) Reset() {
	*c = StreamTokenCounter{}
}

// CountText counts tokens in a single complete string.
func CountText(text string) int {
	var c StreamTokenCounter
	return c.Count(text)
}

func (c *StreamTokenCounter) consumeRune(r rune) {
	if r < utf8.RuneSelf {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			c.punctLen = 0
			c.wsLen = 0
			if c.wordLen%wordCharsPerToken == 0 {
				c.total++
			}
			c.wordLen++
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			c.wordLen = 0
			c.punctLen = 0
			c.wsLen++
			if c.wsLen%wsCharsPerToken == 0 {
				c.total++
			}
		default:
			c.wordLen = 0
			c.wsLen = 0
			if c.punctLen%punctCharsPerToken == 0 {
				c.total++
			}
			c.punctLen++
		}
		return
	}
	c.wordLen = 0
	c.punctLen = 0
	c.wsLen = 0
	if unicode.IsSpace(r) {
		c.wsLen++
		if c.wsLen%wsCharsPerToken == 0 {
			c.total++
		}
		return
	}
	// CJK ideographs, kana, hangul, emoji, and other non-ASCII runes: 1 token each.
	c.total++
}
