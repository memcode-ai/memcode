package provider

import (
	"strings"

	"github.com/memcode-ai/memcode/internal/wire"
)

// thinkTagFilter moves inline <thinking>…</thinking> spans (Amazon Nova
// writes its reasoning into the text channel) to the reasoning channel while
// streaming, holding back only a possible partial tag at a chunk boundary.
type thinkTagFilter struct {
	h      wire.StreamHandler
	in     bool   // inside a thinking span
	carry  string // unflushed tail that may start a tag
	opened bool
}

const (
	thinkOpen  = "<thinking>"
	thinkClose = "</thinking>"
)

func (f *thinkTagFilter) text(d string) {
	s := f.carry + d
	f.carry = ""
	for s != "" {
		tag := thinkOpen
		if f.in {
			tag = thinkClose
		}
		if i := strings.Index(s, tag); i >= 0 {
			f.emit(s[:i])
			f.in = !f.in
			f.opened = f.opened || f.in
			s = strings.TrimLeft(s[i+len(tag):], "\n")
			continue
		}
		// keep a suffix that could be the start of the tag
		keep := 0
		for k := len(tag) - 1; k > 0; k-- {
			if strings.HasSuffix(s, tag[:k]) {
				keep = k
				break
			}
		}
		f.emit(s[:len(s)-keep])
		f.carry = s[len(s)-keep:]
		return
	}
}

func (f *thinkTagFilter) emit(s string) {
	if s == "" {
		return
	}
	if f.in {
		if f.h.Reasoning != nil {
			f.h.Reasoning(s)
		}
		return
	}
	if f.h.Text != nil {
		f.h.Text(s)
	}
}

func (f *thinkTagFilter) flush() {
	if f.carry != "" {
		c := f.carry
		f.carry = ""
		f.emit(c)
	}
}

// stripThinkTags removes <thinking> spans from the final text blocks, so the
// saved history carries only the answer.
func stripThinkTags(blocks []wire.Block) []wire.Block {
	out := blocks[:0]
	for _, b := range blocks {
		if b.Type == "text" && strings.Contains(b.Text, thinkOpen) {
			t := b.Text
			for {
				i := strings.Index(t, thinkOpen)
				if i < 0 {
					break
				}
				j := strings.Index(t[i:], thinkClose)
				if j < 0 {
					t = t[:i]
					break
				}
				t = t[:i] + strings.TrimLeft(t[i+j+len(thinkClose):], "\n")
			}
			b.Text = strings.TrimSpace(t)
			if b.Text == "" {
				continue
			}
		}
		out = append(out, b)
	}
	return out
}
