package server

import (
	"testing"

	gwconfig "github.com/memcode-ai/memcode/internal/gateway/config"
)

// Speech never picks a provider from ambient keys: unconfigured is off even
// with keys exported, and a configured provider without its key is an error,
// not a switch to the other provider.
func TestVoiceIsExplicitlyConfigured(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-x")
	t.Setenv("GEMINI_API_KEY", "g-x")
	if stt, err := newTranscriber(gwconfig.Voice{}); stt != nil || err != nil {
		t.Fatalf("unconfigured transcription picked %T (%v)", stt, err)
	}
	if tts, err := newSpeaker(gwconfig.Voice{}); tts != nil || err != nil {
		t.Fatalf("unconfigured speech picked %T (%v)", tts, err)
	}
	t.Setenv("OPENAI_API_KEY", "")
	v := gwconfig.Voice{Transcribe: gwconfig.SpeechModel{Provider: "openai", Model: "gpt-4o-mini-transcribe"}}
	if stt, err := newTranscriber(v); stt != nil || err == nil {
		t.Fatalf("missing openai key must error, got %T %v", stt, err)
	}
	v.Transcribe = gwconfig.SpeechModel{Provider: "gemini", Model: "gemini-2.5-flash"}
	if stt, err := newTranscriber(v); stt == nil || err != nil {
		t.Fatalf("configured gemini: %T %v", stt, err)
	}
}
