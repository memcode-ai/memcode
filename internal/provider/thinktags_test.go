package provider

import (
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

func TestThinkTagFilterSplitsAcrossChunks(t *testing.T) {
	var text, reason strings.Builder
	f := &thinkTagFilter{h: wire.StreamHandler{Text: func(s string) { text.WriteString(s) }, Reasoning: func(s string) { reason.WriteString(s) }}}
	for _, c := range []string{"<thin", "king> plan it ", "</thi", "nking>\nThe ans", "wer is 4 < 5."} {
		f.text(c)
	}
	f.flush()
	if got := text.String(); got != "The answer is 4 < 5." {
		t.Fatalf("text = %q", got)
	}
	if got := reason.String(); got != " plan it " {
		t.Fatalf("reasoning = %q", got)
	}
	bl := stripThinkTags([]wire.Block{{Type: "text", Text: "<thinking>x</thinking>\nok"}, {Type: "text", Text: "<thinking>only</thinking>"}})
	if len(bl) != 1 || bl[0].Text != "ok" {
		t.Fatalf("stripped = %+v", bl)
	}
}
