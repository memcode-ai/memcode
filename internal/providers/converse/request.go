package converse

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/wire"
)

// request is the encoded, operation-neutral body shared by Converse and
// ConverseStream.
type request struct {
	system    []types.SystemContentBlock
	messages  []types.Message
	tools     *types.ToolConfiguration
	inference *types.InferenceConfiguration
	extra     document.Interface
}

// cachePoint is the Converse cache breakpoint. No TTL is sent: the 1h TTL is
// only accepted by some (Anthropic) models on Bedrock, and an unknown field
// fails validation — the default (5m) is the portable choice.
func cachePoint() types.CachePointBlock {
	return types.CachePointBlock{Type: types.CachePointTypeDefault}
}

// Capability errors: the request needs something the bound model is not
// KNOWN to support. Never silently dropped.
var (
	ErrToolsUnsupported      = errors.New("bedrock converse: the bound model does not support tools")
	ErrToolChoiceUnsupported = errors.New("bedrock converse: the bound model does not support a forced tool choice")
	ErrImagesUnsupported     = errors.New("bedrock converse: the bound model does not support image input")
	ErrDocumentsUnsupported  = errors.New("bedrock converse: the bound model does not support document input")
)

// build encodes r, mirroring the anthropic adapter's prompt layout and cache
// breakpoint policy (cache order is tools → system → messages):
//   - stable system prefix (r.System) followed by a cache point — with the tool
//     cache point this covers the whole stable doctrine+tools prefix;
//   - SystemSession after it, uncached by its own point but covered by the
//     conversation breakpoint;
//   - a cache point after the last tool definition;
//   - a cache point after the last block of the last message (the conversation
//     prefix), and the volatile suffix AFTER it as a trailing text block of the
//     final user message (or a trailing system block when there is no user tail).
//
// Cache points are only emitted when Caps.CachePoints. The caller's slices are
// never mutated.
func (a *Adapter) build(r wire.Request) (request, error) {
	caps := a.opt.Caps
	var out request

	// System.
	if r.System != "" {
		out.system = append(out.system, &types.SystemContentBlockMemberText{Value: r.System})
		if caps.CachePoints {
			out.system = append(out.system, &types.SystemContentBlockMemberCachePoint{Value: cachePoint()})
		}
	}
	if r.SystemSession != "" {
		out.system = append(out.system, &types.SystemContentBlockMemberText{Value: r.SystemSession})
	}
	volatileTail := r.SystemVolatile != "" && len(r.Messages) > 0 && r.Messages[len(r.Messages)-1].Role == "user"
	if r.SystemVolatile != "" && !volatileTail {
		out.system = append(out.system, &types.SystemContentBlockMemberText{Value: r.SystemVolatile})
	}

	// Tools. The provider-hosted web_search pseudo-tool is stripped: this
	// adapter never enables provider-hosted tools.
	fnTools, _ := provcore.SplitWebSearchTool(r.Tools)
	if len(fnTools) > 0 {
		if !caps.Tools {
			return out, fmt.Errorf("%w (request carries %d tool definitions)", ErrToolsUnsupported, len(fnTools))
		}
		cfg := &types.ToolConfiguration{}
		for _, td := range fnTools {
			spec := types.ToolSpecification{
				Name:        aws.String(td.Name),
				InputSchema: &types.ToolInputSchemaMemberJson{Value: document.NewLazyDocument(toolSchema(td.InputSchema))},
			}
			if td.Description != "" {
				spec.Description = aws.String(td.Description)
			}
			cfg.Tools = append(cfg.Tools, &types.ToolMemberToolSpec{Value: spec})
		}
		if caps.CachePoints && !caps.NoToolCachePoint {
			cfg.Tools = append(cfg.Tools, &types.ToolMemberCachePoint{Value: cachePoint()})
		}
		out.tools = cfg
	}
	if r.ToolChoice != "" {
		if !caps.ToolChoice {
			return out, fmt.Errorf("%w (tool %q)", ErrToolChoiceUnsupported, r.ToolChoice)
		}
		found := false
		for _, td := range fnTools {
			found = found || td.Name == r.ToolChoice
		}
		if !found || out.tools == nil {
			return out, fmt.Errorf("bedrock converse: forced tool %q is not among the request's tools", r.ToolChoice)
		}
		out.tools.ToolChoice = &types.ToolChoiceMemberTool{Value: types.SpecificToolChoice{Name: aws.String(r.ToolChoice)}}
	}

	// Messages.
	enc := &encoder{caps: caps, names: map[string]bool{}}
	for _, m := range r.Messages {
		role := types.ConversationRoleUser
		if m.Role == "assistant" {
			role = types.ConversationRoleAssistant
		}
		var content []types.ContentBlock
		for _, b := range m.Blocks {
			cb, err := enc.block(b)
			if err != nil {
				return out, err
			}
			if cb != nil {
				content = append(content, cb)
			}
		}
		if len(content) == 0 {
			continue // Converse rejects an empty message
		}
		// Converse requires alternating roles: fold a same-role run into one turn.
		if n := len(out.messages); n > 0 && out.messages[n-1].Role == role {
			out.messages[n-1].Content = append(out.messages[n-1].Content, content...)
			continue
		}
		out.messages = append(out.messages, types.Message{Role: role, Content: content})
	}
	if n := len(out.messages); n > 0 {
		last := &out.messages[n-1]
		if caps.CachePoints && !(caps.NoToolCachePoint && hasToolContent(last.Content)) {
			last.Content = append(last.Content, &types.ContentBlockMemberCachePoint{Value: cachePoint()})
		}
		if volatileTail && last.Role == types.ConversationRoleUser {
			last.Content = append(last.Content, &types.ContentBlockMemberText{Value: r.SystemVolatile})
		} else if volatileTail {
			// The last wire user message encoded to nothing: keep the suffix in system.
			out.system = append(out.system, &types.SystemContentBlockMemberText{Value: r.SystemVolatile})
		}
	} else if volatileTail {
		out.system = append(out.system, &types.SystemContentBlockMemberText{Value: r.SystemVolatile})
	}

	// Inference config.
	maxTok := r.MaxTokens
	if maxTok <= 0 {
		maxTok = caps.MaxOutput
	}
	if maxTok > 0 {
		out.inference = &types.InferenceConfiguration{MaxTokens: aws.Int32(int32(maxTok))}
	}

	// Effort → model-specific additional request fields.
	if caps.ReasoningFields != nil {
		if f := caps.ReasoningFields(r.Effort); f != nil {
			out.extra = document.NewLazyDocument(f)
		}
	}
	return out, nil
}

// toolSchema returns a JSON-Schema object for a tool, defaulting an empty one.
func toolSchema(m map[string]any) map[string]any {
	if len(m) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if _, ok := m["type"]; ok {
		return m
	}
	full := make(map[string]any, len(m)+1)
	for k, v := range m {
		full[k] = v
	}
	full["type"] = "object"
	return full
}

// encoder converts wire blocks, tracking document names (unique per request).
type encoder struct {
	caps  Capabilities
	names map[string]bool
	docs  int
}

// block converts one wire block; nil means "omit" (blank text, foreign or
// unsupported reasoning).
func (e *encoder) block(b wire.Block) (types.ContentBlock, error) {
	switch b.Type {
	case "text":
		if strings.TrimSpace(b.Text) == "" {
			return nil, nil // Converse rejects blank text blocks
		}
		return &types.ContentBlockMemberText{Value: b.Text}, nil
	case "image":
		img, err := e.image(b)
		if err != nil {
			return nil, err
		}
		return &types.ContentBlockMemberImage{Value: img}, nil
	case "document":
		doc, err := e.document(b)
		if err != nil {
			return nil, err
		}
		return &types.ContentBlockMemberDocument{Value: doc}, nil
	case "tool_use":
		var input any = map[string]any{}
		if len(b.Input) > 0 {
			var v any
			if err := json.Unmarshal(b.Input, &v); err != nil {
				provcore.LogToolInputMalformed("bedrock-converse", err)
			} else if v != nil {
				input = v
			}
		}
		return &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
			ToolUseId: aws.String(b.ID), Name: aws.String(b.Name), Input: document.NewLazyDocument(input),
		}}, nil
	case "tool_result":
		return e.toolResult(b)
	case "thinking", "redacted_thinking":
		return e.reasoning(b)
	}
	// Unknown block: keep its text rather than dropping it silently.
	if strings.TrimSpace(b.Text) == "" {
		return nil, nil
	}
	return &types.ContentBlockMemberText{Value: b.Text}, nil
}

func (e *encoder) reasoning(b wire.Block) (types.ContentBlock, error) {
	// A model not known to round-trip reasoning gets none; an OpenAI reasoning
	// item (id "rs_…") is foreign to every Bedrock model.
	if !e.caps.Reasoning || strings.HasPrefix(b.ID, "rs_") {
		return nil, nil
	}
	if b.Type == "redacted_thinking" {
		data, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			return nil, fmt.Errorf("bedrock converse: redacted reasoning payload is not base64: %w", err)
		}
		return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberRedactedContent{Value: data}}, nil
	}
	// Verbatim: text and signature exactly as received (the signature verifies them).
	rt := types.ReasoningTextBlock{Text: aws.String(b.Thinking)}
	if b.Signature != "" {
		rt.Signature = aws.String(b.Signature)
	}
	return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{Value: rt}}, nil
}

// toolResult maps a tool_result. Status is sent ONLY for errors: Bedrock
// documents the field as supported by a subset of models, so a success result
// carries no status at all.
func (e *encoder) toolResult(b wire.Block) (types.ContentBlock, error) {
	tr := types.ToolResultBlock{ToolUseId: aws.String(b.ToolUseID)}
	if b.IsError {
		tr.Status = types.ToolResultStatusError
	}
	if len(b.ContentBlocks) > 0 {
		for _, cb := range b.ContentBlocks {
			switch cb.Type {
			case "text":
				if strings.TrimSpace(cb.Text) != "" {
					tr.Content = append(tr.Content, &types.ToolResultContentBlockMemberText{Value: cb.Text})
				}
			case "image":
				img, err := e.image(cb)
				if err != nil {
					return nil, err
				}
				tr.Content = append(tr.Content, &types.ToolResultContentBlockMemberImage{Value: img})
			case "document":
				doc, err := e.document(cb)
				if err != nil {
					return nil, err
				}
				tr.Content = append(tr.Content, &types.ToolResultContentBlockMemberDocument{Value: doc})
			}
		}
	} else if strings.TrimSpace(b.Content) != "" {
		tr.Content = []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: b.Content}}
	}
	if len(tr.Content) == 0 {
		// Content is required and blank text is rejected; say so explicitly.
		tr.Content = []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: "(no output)"}}
	}
	return &types.ContentBlockMemberToolResult{Value: tr}, nil
}

func mediaBytes(src *wire.MediaSource, kind string) ([]byte, string, error) {
	if src == nil || src.Data == "" {
		return nil, "", fmt.Errorf("bedrock converse: %s block has no data", kind)
	}
	if src.Type != "" && src.Type != "base64" {
		return nil, "", fmt.Errorf("bedrock converse: %s source type %q is not supported (base64 only)", kind, src.Type)
	}
	data, err := base64.StdEncoding.DecodeString(src.Data)
	if err != nil {
		return nil, "", fmt.Errorf("bedrock converse: %s data is not valid base64: %w", kind, err)
	}
	return data, strings.ToLower(strings.TrimSpace(strings.SplitN(src.MediaType, ";", 2)[0])), nil
}

func (e *encoder) image(b wire.Block) (types.ImageBlock, error) {
	if !e.caps.Images {
		return types.ImageBlock{}, ErrImagesUnsupported
	}
	data, mt, err := mediaBytes(b.Source, "image")
	if err != nil {
		return types.ImageBlock{}, err
	}
	var f types.ImageFormat
	switch mt {
	case "image/png":
		f = types.ImageFormatPng
	case "image/jpeg", "image/jpg":
		f = types.ImageFormatJpeg
	case "image/gif":
		f = types.ImageFormatGif
	case "image/webp":
		f = types.ImageFormatWebp
	default:
		return types.ImageBlock{}, fmt.Errorf("bedrock converse: image media type %q is not supported (png, jpeg, gif, webp)", mt)
	}
	return types.ImageBlock{Format: f, Source: &types.ImageSourceMemberBytes{Value: data}}, nil
}

var docFormats = map[string]types.DocumentFormat{
	"application/pdf":    types.DocumentFormatPdf,
	"text/csv":           types.DocumentFormatCsv,
	"application/msword": types.DocumentFormatDoc,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": types.DocumentFormatDocx,
	"application/vnd.ms-excel": types.DocumentFormatXls,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": types.DocumentFormatXlsx,
	"text/html":       types.DocumentFormatHtml,
	"text/plain":      types.DocumentFormatTxt,
	"text/markdown":   types.DocumentFormatMd,
	"text/x-markdown": types.DocumentFormatMd,
}

func (e *encoder) document(b wire.Block) (types.DocumentBlock, error) {
	if !e.caps.Documents {
		return types.DocumentBlock{}, ErrDocumentsUnsupported
	}
	data, mt, err := mediaBytes(b.Source, "document")
	if err != nil {
		return types.DocumentBlock{}, err
	}
	f, ok := docFormats[mt]
	if !ok {
		return types.DocumentBlock{}, fmt.Errorf("bedrock converse: document media type %q is not supported", mt)
	}
	e.docs++
	return types.DocumentBlock{Name: aws.String(e.docName(b.Name)), Format: f,
		Source: &types.DocumentSourceMemberBytes{Value: data}}, nil
}

// docName returns a Converse-valid, request-unique document name.
func (e *encoder) docName(want string) string {
	base := sanitizeDocName(want)
	if base == "" {
		base = "document-" + strconv.Itoa(e.docs)
	}
	name := base
	for i := 2; e.names[name]; i++ {
		suffix := "-" + strconv.Itoa(i)
		name = truncate(base, maxDocName-len(suffix)) + suffix
	}
	e.names[name] = true
	return name
}

const maxDocName = 200

// sanitizeDocName keeps only what Converse accepts in a document name:
// alphanumerics, single spaces, hyphens, parentheses and square brackets
// (<=200 chars). Everything else becomes a hyphen.
func sanitizeDocName(s string) string {
	var sb strings.Builder
	prevSpace := false
	for _, r := range s {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)), strings.ContainsRune("-()[]", r):
			sb.WriteRune(r)
			prevSpace = false
		case unicode.IsSpace(r):
			if !prevSpace {
				sb.WriteByte(' ')
			}
			prevSpace = true
		default:
			sb.WriteByte('-')
			prevSpace = false
		}
	}
	return strings.TrimSpace(truncate(strings.TrimSpace(sb.String()), maxDocName))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// hasToolContent reports tool_use/tool_result blocks in a message: models
// with NoToolCachePoint (Amazon Nova) reject a cachePoint next to them.
func hasToolContent(blocks []types.ContentBlock) bool {
	for _, b := range blocks {
		switch b.(type) {
		case *types.ContentBlockMemberToolResult, *types.ContentBlockMemberToolUse:
			return true
		}
	}
	return false
}
