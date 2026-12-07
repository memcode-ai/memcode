package gemini

import (
	"context"
	"fmt"
	"os"
	"strings"

	"google.golang.org/genai"
)

// AudioTranscriber transcribes on exactly one configured Gemini model —
// audio-in text-out is a plain generate call, no dedicated speech endpoint.
type AudioTranscriber struct {
	g     *Gemini
	model string
}

// Transcriber binds transcription to model. No default, no fallback.
func (g *Gemini) Transcriber(model string) *AudioTranscriber {
	return &AudioTranscriber{g: g, model: strings.TrimSpace(model)}
}

// Transcribe converts an audio file to text by sending it inline to a
// multimodal generate call. Exported from the provider home so the genai SDK
// stays contained here; the gateway calls it for inbound voice notes when a
// Gemini key is the available credential.
func (t *AudioTranscriber) Transcribe(ctx context.Context, path, mime string) (string, error) {
	g := t.g
	if t.model == "" {
		return "", fmt.Errorf("gemini transcription: no model configured")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if mime == "" {
		mime = "audio/ogg"
	}
	client, err := g.client(ctx)
	if err != nil {
		return "", err
	}
	contents := []*genai.Content{{
		Role: "user",
		Parts: []*genai.Part{
			{Text: "Transcribe this audio verbatim. Output ONLY the transcript text, nothing else."},
			{InlineData: &genai.Blob{MIMEType: mime, Data: data}},
		},
	}}
	resp, err := client.Models.GenerateContent(ctx, t.model, contents, nil)
	if err != nil {
		return "", fmt.Errorf("gemini transcription: %w", err)
	}
	text := strings.TrimSpace(resp.Text())
	if text == "" {
		return "", fmt.Errorf("gemini transcription: empty text")
	}
	return text, nil
}
