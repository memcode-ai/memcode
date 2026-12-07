package openai

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	oai "github.com/openai/openai-go/v3"
)

// AudioTranscriber transcribes on exactly one configured model.
type AudioTranscriber struct {
	o     *OpenAI
	model string
}

// Transcriber binds transcription to model. A failure surfaces; there is no
// fallback model.
func (o *OpenAI) Transcriber(model string) *AudioTranscriber {
	return &AudioTranscriber{o: o, model: strings.TrimSpace(model)}
}

// Transcribe converts an audio file (ogg/mp3/m4a/wav/…) to text via the audio
// transcriptions endpoint on the configured model. Exported from the provider
// home so the OpenAI SDK stays contained here.
func (t *AudioTranscriber) Transcribe(ctx context.Context, path, mime string) (string, error) {
	if t.model == "" {
		return "", fmt.Errorf("openai transcription: no model configured")
	}
	return t.o.transcribeWith(ctx, path, t.model)
}

// AudioSpeaker synthesizes speech on exactly one configured model and voice.
type AudioSpeaker struct {
	o            *OpenAI
	model, voice string
}

// Speaker binds speech synthesis to model and voice.
func (o *OpenAI) Speaker(model, voice string) *AudioSpeaker {
	return &AudioSpeaker{o: o, model: strings.TrimSpace(model), voice: strings.TrimSpace(voice)}
}

func (o *OpenAI) transcribeWith(ctx context.Context, path, model string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	client := o.client()
	resp, err := client.Audio.Transcriptions.New(ctx, oai.AudioTranscriptionNewParams{
		File:  f,
		Model: oai.AudioModel(model),
	})
	if err != nil {
		return "", fmt.Errorf("openai transcription (%s): %w", model, err)
	}
	text := strings.TrimSpace(resp.Text)
	if text == "" {
		return "", fmt.Errorf("openai transcription (%s): empty text", model)
	}
	return text, nil
}

// Speak synthesizes speech for text on the configured model/voice and returns OGG/Opus bytes — the container
// chat platforms accept as a voice note directly, so no transcoding step (and
// no ffmpeg) is needed anywhere downstream.
func (sp *AudioSpeaker) Speak(ctx context.Context, text string) ([]byte, error) {
	if sp.model == "" || sp.voice == "" {
		return nil, fmt.Errorf("openai speech: model and voice must be configured")
	}
	client := sp.o.client()
	resp, err := client.Audio.Speech.New(ctx, oai.AudioSpeechNewParams{
		Input:          text,
		Model:          oai.SpeechModel(sp.model),
		Voice:          oai.AudioSpeechNewParamsVoiceUnion{OfString: oai.String(sp.voice)},
		ResponseFormat: oai.AudioSpeechNewParamsResponseFormatOpus,
	})
	if err != nil {
		return nil, fmt.Errorf("openai speech: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 25<<20))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("openai speech: empty audio")
	}
	return data, nil
}
