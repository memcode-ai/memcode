package converse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// ---- fakes ----

type fakeStream struct {
	ch     chan types.ConverseStreamOutput
	err    error
	mu     sync.Mutex
	closed bool
}

func newFakeStream(err error, evs ...types.ConverseStreamOutput) *fakeStream {
	ch := make(chan types.ConverseStreamOutput, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return &fakeStream{ch: ch, err: err}
}

func (s *fakeStream) Events() <-chan types.ConverseStreamOutput { return s.ch }
func (s *fakeStream) Err() error                                { return s.err }
func (s *fakeStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.err
}

type fakeRT struct {
	mu        sync.Mutex
	streamIns []*bedrockruntime.ConverseStreamInput
	streams   []func() (eventStream, error) // one per attempt
	convIns   []*bedrockruntime.ConverseInput
	convOut   *bedrockruntime.ConverseOutput
	convErrs  []error
}

func (f *fakeRT) Converse(_ context.Context, in *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.convIns = append(f.convIns, in)
	if n := len(f.convIns); n <= len(f.convErrs) && f.convErrs[n-1] != nil {
		return nil, f.convErrs[n-1]
	}
	return f.convOut, nil
}

func (f *fakeRT) ConverseStream(context.Context, *bedrockruntime.ConverseStreamInput, ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error) {
	return nil, errors.New("tests use openStream")
}

func (f *fakeRT) openStream(_ context.Context, in *bedrockruntime.ConverseStreamInput) (eventStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamIns = append(f.streamIns, in)
	i := len(f.streamIns) - 1
	if i >= len(f.streams) {
		return newFakeStream(nil, stopEv(types.StopReasonEndTurn)), nil
	}
	return f.streams[i]()
}

func streamOf(err error, evs ...types.ConverseStreamOutput) func() (eventStream, error) {
	return func() (eventStream, error) { return newFakeStream(err, evs...), nil }
}

// ---- event helpers ----

func textEv(idx int32, s string) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
		ContentBlockIndex: aws.Int32(idx), Delta: &types.ContentBlockDeltaMemberText{Value: s}}}
}

func toolStartEv(idx int32, id, name string) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberContentBlockStart{Value: types.ContentBlockStartEvent{
		ContentBlockIndex: aws.Int32(idx),
		Start:             &types.ContentBlockStartMemberToolUse{Value: types.ToolUseBlockStart{ToolUseId: aws.String(id), Name: aws.String(name)}}}}
}

func toolDeltaEv(idx int32, js string) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
		ContentBlockIndex: aws.Int32(idx), Delta: &types.ContentBlockDeltaMemberToolUse{Value: types.ToolUseBlockDelta{Input: aws.String(js)}}}}
}

func reasonEv(idx int32, d types.ReasoningContentBlockDelta) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
		ContentBlockIndex: aws.Int32(idx), Delta: &types.ContentBlockDeltaMemberReasoningContent{Value: d}}}
}

func blockStopEv(idx int32) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberContentBlockStop{Value: types.ContentBlockStopEvent{ContentBlockIndex: aws.Int32(idx)}}
}

func stopEv(sr types.StopReason) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberMessageStop{Value: types.MessageStopEvent{StopReason: sr}}
}

func metaEv(in, out, read, write int32) types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberMetadata{Value: types.ConverseStreamMetadataEvent{Usage: &types.TokenUsage{
		InputTokens: aws.Int32(in), OutputTokens: aws.Int32(out), TotalTokens: aws.Int32(in + out + read + write),
		CacheReadInputTokens: aws.Int32(read), CacheWriteInputTokens: aws.Int32(write)}}}
}

var allCaps = Capabilities{Tools: true, ToolChoice: true, CachePoints: true, Images: true, Documents: true, Reasoning: true}

func docJSON(t *testing.T, d document.Interface) map[string]any {
	t.Helper()
	b, err := d.MarshalSmithyDocument()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func sysKinds(sys []types.SystemContentBlock) []string {
	var out []string
	for _, s := range sys {
		switch v := s.(type) {
		case *types.SystemContentBlockMemberText:
			out = append(out, "text:"+v.Value)
		case *types.SystemContentBlockMemberCachePoint:
			out = append(out, "cache")
		}
	}
	return out
}

func contentKinds(c []types.ContentBlock) []string {
	var out []string
	for _, b := range c {
		switch v := b.(type) {
		case *types.ContentBlockMemberText:
			out = append(out, "text:"+v.Value)
		case *types.ContentBlockMemberCachePoint:
			out = append(out, "cache")
		case *types.ContentBlockMemberToolUse:
			out = append(out, "tool_use:"+aws.ToString(v.Value.ToolUseId))
		case *types.ContentBlockMemberToolResult:
			out = append(out, "tool_result:"+aws.ToString(v.Value.ToolUseId))
		case *types.ContentBlockMemberImage:
			out = append(out, "image")
		case *types.ContentBlockMemberDocument:
			out = append(out, "document")
		case *types.ContentBlockMemberReasoningContent:
			out = append(out, "reasoning")
		default:
			out = append(out, "?")
		}
	}
	return out
}

func eq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%s:\n got  %q\n want %q", what, got, want)
	}
}

func baseReq() wire.Request {
	return wire.Request{
		Model:          "us.meta.llama4-maverick-17b-instruct-v1:0",
		System:         "STABLE",
		SystemSession:  "SESSION",
		SystemVolatile: "VOLATILE",
		Messages:       []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}},
	}
}

// ---- request mapping ----

func TestSystemAndCachePoints(t *testing.T) {
	r := baseReq()
	r.Tools = []wire.ToolDef{{Name: "read", Description: "read a file", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}

	t.Run("on", func(t *testing.T) {
		a := New(&fakeRT{}, Options{Caps: allCaps})
		req, err := a.build(r)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "system", sysKinds(req.system), []string{"text:STABLE", "cache", "text:SESSION"})
		eq(t, "last message", contentKinds(req.messages[0].Content), []string{"text:hi", "cache", "text:VOLATILE"})
		if n := len(req.tools.Tools); n != 2 {
			t.Fatalf("tools = %d, want spec + cache point", n)
		}
		if _, ok := req.tools.Tools[1].(*types.ToolMemberCachePoint); !ok {
			t.Fatalf("last tool entry = %T, want cache point", req.tools.Tools[1])
		}
	})
	t.Run("off", func(t *testing.T) {
		c := allCaps
		c.CachePoints = false
		a := New(&fakeRT{}, Options{Caps: c})
		req, err := a.build(r)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "system", sysKinds(req.system), []string{"text:STABLE", "text:SESSION"})
		eq(t, "last message", contentKinds(req.messages[0].Content), []string{"text:hi", "text:VOLATILE"})
		if len(req.tools.Tools) != 1 {
			t.Fatalf("tools = %d, want 1 (no cache point)", len(req.tools.Tools))
		}
	})
	t.Run("volatile without user tail stays in system", func(t *testing.T) {
		r := baseReq()
		r.Messages = append(r.Messages, wire.Message{Role: "assistant", Blocks: []wire.Block{wire.TextBlock("prefill")}})
		req, err := New(&fakeRT{}, Options{Caps: allCaps}).build(r)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "system", sysKinds(req.system), []string{"text:STABLE", "cache", "text:SESSION", "text:VOLATILE"})
	})
	t.Run("caller history untouched", func(t *testing.T) {
		r := baseReq()
		if _, err := New(&fakeRT{}, Options{Caps: allCaps}).build(r); err != nil {
			t.Fatal(err)
		}
		if len(r.Messages[0].Blocks) != 1 {
			t.Fatal("caller's message mutated")
		}
	})
}

func TestToolsMapping(t *testing.T) {
	r := baseReq()
	r.Tools = []wire.ToolDef{
		{Name: "read", Description: "read", InputSchema: map[string]any{"type": "object", "required": []any{"path"}, "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		{Name: provcore.WebSearchToolName, Description: "search"},
		{Name: "noschema"},
	}
	r.ToolChoice = "read"
	req, err := New(&fakeRT{}, Options{Caps: Capabilities{Tools: true, ToolChoice: true}}).build(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.tools.Tools) != 2 {
		t.Fatalf("tools = %d, want 2 (web_search stripped, no cache point)", len(req.tools.Tools))
	}
	spec := req.tools.Tools[0].(*types.ToolMemberToolSpec).Value
	if aws.ToString(spec.Name) != "read" || aws.ToString(spec.Description) != "read" {
		t.Fatalf("spec = %+v", spec)
	}
	schema := docJSON(t, spec.InputSchema.(*types.ToolInputSchemaMemberJson).Value)
	if schema["type"] != "object" || schema["required"].([]any)[0] != "path" {
		t.Fatalf("schema = %v", schema)
	}
	empty := docJSON(t, req.tools.Tools[1].(*types.ToolMemberToolSpec).Value.InputSchema.(*types.ToolInputSchemaMemberJson).Value)
	if empty["type"] != "object" {
		t.Fatalf("default schema = %v", empty)
	}
	tc, ok := req.tools.ToolChoice.(*types.ToolChoiceMemberTool)
	if !ok || aws.ToString(tc.Value.Name) != "read" {
		t.Fatalf("tool choice = %#v", req.tools.ToolChoice)
	}
}

func TestCapabilityErrors(t *testing.T) {
	tools := []wire.ToolDef{{Name: "read"}}
	cases := []struct {
		name string
		caps Capabilities
		mut  func(*wire.Request)
		want error
	}{
		{"tools", Capabilities{}, func(r *wire.Request) { r.Tools = tools }, ErrToolsUnsupported},
		{"tool choice", Capabilities{Tools: true}, func(r *wire.Request) { r.Tools = tools; r.ToolChoice = "read" }, ErrToolChoiceUnsupported},
		{"image", Capabilities{}, func(r *wire.Request) {
			r.Messages[0].Blocks = append(r.Messages[0].Blocks, wire.ImageBlock("image/png", []byte("png")))
		}, ErrImagesUnsupported},
		{"document", Capabilities{}, func(r *wire.Request) {
			r.Messages[0].Blocks = append(r.Messages[0].Blocks, wire.DocumentBlock("application/pdf", []byte("%PDF")))
		}, ErrDocumentsUnsupported},
		{"tool result image", Capabilities{Tools: true}, func(r *wire.Request) {
			r.Messages[0].Blocks = []wire.Block{wire.ToolResultBlocks("t1", []wire.Block{wire.ImageBlock("image/png", []byte("x"))}, false)}
		}, ErrImagesUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := baseReq()
			c.mut(&r)
			fr := &fakeRT{}
			_, err := New(fr, Options{Caps: c.caps}).Stream(context.Background(), r, wire.StreamHandler{})
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if len(fr.streamIns) != 0 {
				t.Fatal("request was sent despite the capability error")
			}
		})
	}
	t.Run("web_search alone is fine without tools cap", func(t *testing.T) {
		r := baseReq()
		r.Tools = []wire.ToolDef{{Name: provcore.WebSearchToolName}}
		req, err := New(&fakeRT{}, Options{}).build(r)
		if err != nil || req.tools != nil {
			t.Fatalf("err=%v tools=%v", err, req.tools)
		}
	})
	t.Run("forced unknown tool", func(t *testing.T) {
		r := baseReq()
		r.Tools = tools
		r.ToolChoice = "nope"
		if _, err := New(&fakeRT{}, Options{Caps: allCaps}).build(r); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestHistoryMapping(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G'}
	r := wire.Request{Model: "m", Messages: []wire.Message{
		{Role: "user", Blocks: []wire.Block{wire.TextBlock("look"), wire.ImageBlock("image/png", png),
			{Type: "document", Name: "my report?.pdf", Source: &wire.MediaSource{Type: "base64", MediaType: "application/pdf", Data: base64.StdEncoding.EncodeToString([]byte("%PDF"))}},
			wire.DocumentBlock("text/markdown", []byte("# hi"))}},
		{Role: "assistant", Blocks: []wire.Block{
			{Type: "thinking", Thinking: "hmm", Signature: "sig-1"},
			{Type: "redacted_thinking", Data: base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
			{Type: "thinking", ID: "rs_foreign", Thinking: "openai"},
			wire.TextBlock(""),
			{Type: "tool_use", ID: "t1", Name: "read", Input: json.RawMessage(`{"path":"a"}`)},
			{Type: "tool_use", ID: "t2", Name: "read"},
		}},
		{Role: "user", Blocks: []wire.Block{
			{Type: "tool_result", ToolUseID: "t1", Content: "contents"},
			{Type: "tool_result", ToolUseID: "t2", Content: "boom", IsError: true},
		}},
		{Role: "user", Blocks: []wire.Block{wire.ToolResultBlocks("t3", []wire.Block{wire.TextBlock("shot"), wire.ImageBlock("image/jpeg", png)}, false)}},
	}}
	c := allCaps
	c.CachePoints = false
	req, err := New(&fakeRT{}, Options{Caps: c}).build(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.messages) != 3 {
		t.Fatalf("messages = %d, want 3 (consecutive user turns folded)", len(req.messages))
	}
	eq(t, "user", contentKinds(req.messages[0].Content), []string{"text:look", "image", "document", "document"})
	img := req.messages[0].Content[1].(*types.ContentBlockMemberImage).Value
	if img.Format != types.ImageFormatPng || string(img.Source.(*types.ImageSourceMemberBytes).Value) != string(png) {
		t.Fatalf("image = %+v", img)
	}
	d1 := req.messages[0].Content[2].(*types.ContentBlockMemberDocument).Value
	if d1.Format != types.DocumentFormatPdf || aws.ToString(d1.Name) != "my report--pdf" || string(d1.Source.(*types.DocumentSourceMemberBytes).Value) != "%PDF" {
		t.Fatalf("doc1 = %+v name=%q", d1, aws.ToString(d1.Name))
	}
	d2 := req.messages[0].Content[3].(*types.ContentBlockMemberDocument).Value
	if d2.Format != types.DocumentFormatMd || aws.ToString(d2.Name) != "document-2" {
		t.Fatalf("doc2 = %+v name=%q", d2, aws.ToString(d2.Name))
	}

	eq(t, "assistant", contentKinds(req.messages[1].Content), []string{"reasoning", "reasoning", "tool_use:t1", "tool_use:t2"})
	rt := req.messages[1].Content[0].(*types.ContentBlockMemberReasoningContent).Value.(*types.ReasoningContentBlockMemberReasoningText).Value
	if aws.ToString(rt.Text) != "hmm" || aws.ToString(rt.Signature) != "sig-1" {
		t.Fatalf("reasoning = %+v", rt)
	}
	red := req.messages[1].Content[1].(*types.ContentBlockMemberReasoningContent).Value.(*types.ReasoningContentBlockMemberRedactedContent).Value
	if string(red) != "\x01\x02\x03" {
		t.Fatalf("redacted = %v", red)
	}
	tu1 := req.messages[1].Content[2].(*types.ContentBlockMemberToolUse).Value
	if aws.ToString(tu1.Name) != "read" || docJSON(t, tu1.Input)["path"] != "a" {
		t.Fatalf("tool_use = %+v", tu1)
	}
	if got := docJSON(t, req.messages[1].Content[3].(*types.ContentBlockMemberToolUse).Value.Input); len(got) != 0 {
		t.Fatalf("empty tool input = %v, want {}", got)
	}

	eq(t, "results", contentKinds(req.messages[2].Content), []string{"tool_result:t1", "tool_result:t2", "tool_result:t3"})
	ok := req.messages[2].Content[0].(*types.ContentBlockMemberToolResult).Value
	if ok.Status != "" || ok.Content[0].(*types.ToolResultContentBlockMemberText).Value != "contents" {
		t.Fatalf("ok result = %+v", ok)
	}
	bad := req.messages[2].Content[1].(*types.ContentBlockMemberToolResult).Value
	if bad.Status != types.ToolResultStatusError {
		t.Fatalf("error result status = %q", bad.Status)
	}
	rich := req.messages[2].Content[2].(*types.ContentBlockMemberToolResult).Value
	if len(rich.Content) != 2 {
		t.Fatalf("rich result = %+v", rich)
	}
	if _, ok := rich.Content[1].(*types.ToolResultContentBlockMemberImage); !ok {
		t.Fatalf("rich[1] = %T", rich.Content[1])
	}

	// A model not known to round-trip reasoning gets none of it.
	c.Reasoning = false
	req, err = New(&fakeRT{}, Options{Caps: c}).build(r)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "assistant no-reasoning", contentKinds(req.messages[1].Content), []string{"tool_use:t1", "tool_use:t2"})
}

func TestSanitizeDocName(t *testing.T) {
	long := strings.Repeat("a", 300)
	for in, want := range map[string]string{
		"report (v2) [final]": "report (v2) [final]",
		"a   b\t\nc":          "a b c",
		"x/y.z":               "x-y-z",
		"  ":                  "",
		long:                  long[:200],
	} {
		if got := sanitizeDocName(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	e := &encoder{names: map[string]bool{}}
	if a, b := e.docName("same"), e.docName("same"); a == b {
		t.Fatalf("duplicate names %q %q", a, b)
	}
}

func TestEffortAndMaxTokens(t *testing.T) {
	var gotEffort wire.Effort
	c := Capabilities{MaxOutput: 8192, ReasoningFields: func(e wire.Effort) map[string]any {
		gotEffort = e
		if e == wire.EffortOff {
			return nil
		}
		return map[string]any{"reasoning_config": map[string]any{"type": "enabled", "max_reasoning_effort": string(e)}}
	}}
	a := New(&fakeRT{}, Options{Caps: c})

	r := baseReq()
	r.Effort = wire.EffortHigh
	req, err := a.build(r)
	if err != nil {
		t.Fatal(err)
	}
	if gotEffort != wire.EffortHigh {
		t.Fatalf("effort passed = %q", gotEffort)
	}
	if m := docJSON(t, req.extra); m["reasoning_config"].(map[string]any)["max_reasoning_effort"] != "high" {
		t.Fatalf("extra = %v", m)
	}
	if aws.ToInt32(req.inference.MaxTokens) != 8192 {
		t.Fatalf("max tokens = %d, want catalog 8192", aws.ToInt32(req.inference.MaxTokens))
	}

	r.Effort = wire.EffortOff
	r.MaxTokens = 100
	req, _ = a.build(r)
	if req.extra != nil {
		t.Fatal("EffortOff should send no extra fields")
	}
	if aws.ToInt32(req.inference.MaxTokens) != 100 {
		t.Fatalf("max tokens = %d, want 100", aws.ToInt32(req.inference.MaxTokens))
	}

	req, _ = New(&fakeRT{}, Options{}).build(baseReq())
	if req.inference != nil || req.extra != nil {
		t.Fatal("unknown MaxOutput / no ReasoningFields should send nothing")
	}
}

// ---- streaming ----

func TestStreamAssemblesTextAndParallelTools(t *testing.T) {
	fr := &fakeRT{streams: []func() (eventStream, error){streamOf(nil,
		&types.ConverseStreamOutputMemberMessageStart{Value: types.MessageStartEvent{Role: types.ConversationRoleAssistant}},
		reasonEv(0, &types.ReasoningContentBlockDeltaMemberText{Value: "think "}),
		reasonEv(0, &types.ReasoningContentBlockDeltaMemberText{Value: "more"}),
		reasonEv(0, &types.ReasoningContentBlockDeltaMemberSignature{Value: "SIG"}),
		blockStopEv(0),
		textEv(1, "Reading "),
		textEv(1, "both."),
		blockStopEv(1),
		toolStartEv(2, "tu-a", "read"),
		toolDeltaEv(2, `{"path":`),
		toolDeltaEv(2, `"a.go"}`),
		blockStopEv(2),
		toolStartEv(3, "tu-b", "list"),
		blockStopEv(3),
		reasonEv(4, &types.ReasoningContentBlockDeltaMemberRedactedContent{Value: []byte("xyz")}),
		stopEv(types.StopReasonToolUse),
		metaEv(120, 40, 1000, 50),
	)}}
	a := New(fr, Options{Backend: "bedrock:test", Model: "llama-4", Caps: allCaps})
	var text, reasoning strings.Builder
	var usageCalls [][2]int
	resp, err := a.Stream(context.Background(), baseReq(), wire.StreamHandler{
		Text:      func(s string) { text.WriteString(s) },
		Reasoning: func(s string) { reasoning.WriteString(s) },
		Usage:     func(i, o int) { usageCalls = append(usageCalls, [2]int{i, o}) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Reading both." || reasoning.String() != "think more" {
		t.Fatalf("text=%q reasoning=%q", text.String(), reasoning.String())
	}
	if aws.ToString(fr.streamIns[0].ModelId) != "us.meta.llama4-maverick-17b-instruct-v1:0" {
		t.Fatalf("model id = %q", aws.ToString(fr.streamIns[0].ModelId))
	}
	if resp.StopReason != "tool_use" || resp.Model != "llama-4" || resp.Backend != "bedrock:test" {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.InputTokens != 120 || resp.OutputTokens != 40 || resp.CacheReadTokens != 1000 || resp.CacheWriteTokens != 50 || resp.ReasoningTokens != 0 {
		t.Fatalf("usage = %+v", resp)
	}
	if resp.TotalInput() != 1170 {
		t.Fatalf("total input = %d", resp.TotalInput())
	}
	if len(usageCalls) != 1 || usageCalls[0] != [2]int{120, 40} {
		t.Fatalf("usage calls = %v", usageCalls)
	}
	if len(resp.Blocks) != 5 {
		t.Fatalf("blocks = %+v", resp.Blocks)
	}
	if b := resp.Blocks[0]; b.Type != "thinking" || b.Thinking != "think more" || b.Signature != "SIG" {
		t.Fatalf("thinking = %+v", b)
	}
	if b := resp.Blocks[1]; b.Type != "text" || b.Text != "Reading both." {
		t.Fatalf("text = %+v", b)
	}
	tus := resp.ToolUses()
	if len(tus) != 2 || tus[0].ID != "tu-a" || string(tus[0].Input) != `{"path":"a.go"}` || tus[1].ID != "tu-b" || tus[1].Name != "list" || string(tus[1].Input) != "{}" {
		t.Fatalf("tool uses = %+v", tus)
	}
	if b := resp.Blocks[4]; b.Type != "redacted_thinking" || b.Data != base64.StdEncoding.EncodeToString([]byte("xyz")) {
		t.Fatalf("redacted = %+v", b)
	}

	// Round trip: the assembled assistant turn re-encodes reasoning verbatim.
	r := baseReq()
	r.Messages = append(r.Messages, wire.Message{Role: "assistant", Blocks: resp.Blocks},
		wire.Message{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "tu-a", Content: "x"}, {Type: "tool_result", ToolUseID: "tu-b", Content: "y"}}})
	req, err := a.build(r)
	if err != nil {
		t.Fatal(err)
	}
	asst := req.messages[1].Content
	rt := asst[0].(*types.ContentBlockMemberReasoningContent).Value.(*types.ReasoningContentBlockMemberReasoningText).Value
	if aws.ToString(rt.Text) != "think more" || aws.ToString(rt.Signature) != "SIG" {
		t.Fatalf("round-trip reasoning = %+v", rt)
	}
	if red := asst[4].(*types.ContentBlockMemberReasoningContent).Value.(*types.ReasoningContentBlockMemberRedactedContent).Value; string(red) != "xyz" {
		t.Fatalf("round-trip redacted = %q", red)
	}
}

func TestStopReasons(t *testing.T) {
	text := []wire.Block{{Type: "text", Text: "x"}}
	tool := []wire.Block{{Type: "tool_use", ID: "1"}}
	for _, c := range []struct {
		in     types.StopReason
		blocks []wire.Block
		want   string
	}{
		{types.StopReasonEndTurn, text, "end_turn"},
		{types.StopReasonStopSequence, text, "end_turn"},
		{types.StopReasonToolUse, tool, "tool_use"},
		{types.StopReasonEndTurn, tool, "tool_use"},
		{types.StopReasonMaxTokens, text, "max_tokens"},
		{types.StopReasonModelContextWindowExceeded, text, "max_tokens"},
		{types.StopReasonGuardrailIntervened, text, "guardrail_intervened"},
		{types.StopReasonContentFiltered, nil, "content_filtered"},
	} {
		if got := mapStopReason(c.in, c.blocks); got != c.want {
			t.Errorf("%s → %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStreamErrorEventNoRetryAfterEmit(t *testing.T) {
	throttle := &types.ThrottlingException{Message: aws.String("slow down")}
	fs := newFakeStream(throttle, textEv(0, "partial"))
	fr := &fakeRT{streams: []func() (eventStream, error){func() (eventStream, error) { return fs, nil }}}
	resp, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{Text: func(string) {}})
	if err == nil {
		t.Fatal("want error")
	}
	var te *types.ThrottlingException
	if !errors.As(err, &te) {
		t.Fatalf("original error not reachable: %v", err)
	}
	if len(fr.streamIns) != 1 {
		t.Fatalf("attempts = %d, want 1 (output already emitted)", len(fr.streamIns))
	}
	if !fs.closed {
		t.Fatal("stream not closed")
	}
	if resp.Backend != "bedrock" {
		t.Fatalf("backend = %q", resp.Backend)
	}
}

func TestStreamRetriesBeforeEmit(t *testing.T) {
	fr := &fakeRT{streams: []func() (eventStream, error){
		func() (eventStream, error) {
			return nil, &types.ServiceUnavailableException{Message: aws.String("busy")}
		},
		streamOf(nil, textEv(0, "ok"), stopEv(types.StopReasonEndTurn), metaEv(1, 1, 0, 0)),
	}}
	resp, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{})
	if err != nil {
		t.Fatal(err)
	}
	if len(fr.streamIns) != 2 || resp.Text() != "ok" || resp.StopReason != "end_turn" {
		t.Fatalf("attempts=%d resp=%+v", len(fr.streamIns), resp)
	}
}

func TestStreamWithoutMessageStopErrors(t *testing.T) {
	fr := &fakeRT{streams: []func() (eventStream, error){streamOf(nil, textEv(0, "cut"))}}
	if _, err := New(fr, Options{Caps: allCaps}).Stream(context.Background(), baseReq(), wire.StreamHandler{}); err == nil {
		t.Fatal("want error for a truncated stream")
	}
}

// ---- Complete ----

func TestComplete(t *testing.T) {
	fr := &fakeRT{convOut: &bedrockruntime.ConverseOutput{
		StopReason: types.StopReasonToolUse,
		Usage:      &types.TokenUsage{InputTokens: aws.Int32(10), OutputTokens: aws.Int32(5), CacheReadInputTokens: aws.Int32(7)},
		Output: &types.ConverseOutputMemberMessage{Value: types.Message{Role: types.ConversationRoleAssistant, Content: []types.ContentBlock{
			&types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{Value: types.ReasoningTextBlock{Text: aws.String("r"), Signature: aws.String("s")}}},
			&types.ContentBlockMemberText{Value: "hello"},
			&types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{ToolUseId: aws.String("a"), Name: aws.String("read"), Input: document.NewLazyDocument(map[string]any{"p": 1})}},
			&types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{ToolUseId: aws.String("b"), Name: aws.String("read"), Input: document.NewLazyDocument(map[string]any{})}},
		}}},
	}}
	r := baseReq()
	r.Tools = []wire.ToolDef{{Name: "read"}}
	resp, err := New(fr, Options{Model: "canon", Caps: allCaps}).Complete(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	in := fr.convIns[0]
	if aws.ToString(in.ModelId) != r.Model || in.ToolConfig == nil || len(in.System) != 3 {
		t.Fatalf("input = %+v", in)
	}
	if resp.StopReason != "tool_use" || resp.Text() != "hello" || resp.InputTokens != 10 || resp.CacheReadTokens != 7 || resp.Model != "canon" {
		t.Fatalf("resp = %+v", resp)
	}
	tus := resp.ToolUses()
	if len(tus) != 2 || string(tus[0].Input) != `{"p":1}` || string(tus[1].Input) != `{}` {
		t.Fatalf("tool uses = %+v", tus)
	}
	if resp.Blocks[0].Type != "thinking" || resp.Blocks[0].Signature != "s" {
		t.Fatalf("thinking = %+v", resp.Blocks[0])
	}
}

func TestCompleteNonRetryableError(t *testing.T) {
	fr := &fakeRT{convErrs: []error{&types.AccessDeniedException{Message: aws.String("no access")}}}
	_, err := New(fr, Options{Caps: allCaps}).Complete(context.Background(), baseReq())
	var ad *types.AccessDeniedException
	if !errors.As(err, &ad) || len(fr.convIns) != 1 {
		t.Fatalf("err=%v attempts=%d", err, len(fr.convIns))
	}
	if !strings.Contains(err.Error(), "AccessDeniedException") {
		t.Fatalf("message = %q", err.Error())
	}
	if l := provcore.Classify(err); l.Class != provcore.ClassAuth {
		t.Fatalf("class = %v", l.Class)
	}
}

// ---- error classification ----

func TestClassifyError(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{
		{&types.AccessDeniedException{}, 403},
		{&types.ThrottlingException{}, 429},
		{&types.ValidationException{}, 400},
		{&types.ServiceQuotaExceededException{}, 429},
		{&types.ModelNotReadyException{}, 503},
		{&types.ModelTimeoutException{}, 408},
		{&types.ServiceUnavailableException{}, 503},
		{&types.InternalServerException{}, 500},
		{&types.ModelErrorException{}, 502},
		{&types.ResourceNotFoundException{}, 404},
		{&types.ModelStreamErrorException{}, 502},
		{&smithy.GenericAPIError{Code: "Weird", Fault: smithy.FaultServer}, 500},
	} {
		got, _, ok := ClassifyError(c.err)
		if !ok || got != c.want {
			t.Errorf("%T → %d (ok=%v), want %d", c.err, got, ok, c.want)
		}
		if pg, _, pok := provcore.APIErrorInfo(c.err); !pok || pg != c.want {
			t.Errorf("provcore.APIErrorInfo(%T) = %d, want %d (registration)", c.err, pg, c.want)
		}
	}
	if _, _, ok := ClassifyError(errors.New("plain")); ok {
		t.Error("plain error classified as API error")
	}

	// Wrapped in the SDK's HTTP response error: header + request id survive.
	hdr := http.Header{"Retry-After": []string{"3"}}
	wrapped := &awshttp.ResponseError{RequestID: "req-123", ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 429, Header: hdr}},
		Err:      &types.ThrottlingException{Message: aws.String("Too many tokens")},
	}}
	st, h, ok := ClassifyError(wrapped)
	if !ok || st != 429 || h.Get("Retry-After") != "3" {
		t.Fatalf("wrapped → %d %v %v", st, h, ok)
	}
	err := New(nil, Options{Backend: "bedrock:x"}).wrapErr(wrapped)
	if !strings.Contains(err.Error(), "req-123") || !strings.Contains(err.Error(), "ThrottlingException") {
		t.Fatalf("message = %q", err.Error())
	}
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.RequestID != "req-123" {
		t.Fatal("ResponseError not reachable")
	}
	if l := provcore.Classify(err); l.Class != provcore.ClassRateLimit || l.Code != "ThrottlingException" {
		t.Fatalf("classify = %+v", l)
	}

	// Context overflow is surfaced as the shared overflow error, original reachable.
	ov := New(nil, Options{}).wrapErr(&types.ValidationException{Message: aws.String("Input is too long for requested model.")})
	var coe *provcore.ContextOverflowError
	var ve *types.ValidationException
	if !errors.As(ov, &coe) || !errors.As(ov, &ve) {
		t.Fatalf("overflow = %v", ov)
	}
}
