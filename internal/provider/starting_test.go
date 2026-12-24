package provider

import "testing"

func TestStartingModel(t *testing.T) {
	pins := []PinnableModel{{Label: "opus"}, {Label: "sonnet"}, {Label: "terra"}, {Label: "haiku"}}
	gateway := func(string) []string { return []string{SourceGateway} }
	ownOpenAI := func(label string) []string {
		if label == "terra" {
			return []string{"ownkey:openai"}
		}
		return nil
	}
	pick := func(pins []PinnableModel, exhausted bool, sources func(string) []string) string {
		m, _ := StartingModel(pins, exhausted, sources, "sonnet")
		return m.Label
	}

	if got := pick(pins, false, gateway); got != "sonnet" {
		t.Errorf("usable default: got %q", got)
	}
	// Disabled default (absent from pins): never a disabled model.
	if got := pick([]PinnableModel{pins[0], pins[3]}, false, gateway); got == "sonnet" || got == "" {
		t.Errorf("disabled default: got %q", got)
	}
	if got := pick(pins, false, ownOpenAI); got != "terra" {
		t.Errorf("only an OpenAI key: got %q", got)
	}
	keyed := []PinnableModel{{Label: "sonnet"}, {Label: "terra", Byok: true}}
	if got := pick(keyed, true, gateway); got != "terra" {
		t.Errorf("no credits, one key: got %q", got)
	}
	if _, ok := StartingModel(pins, true, gateway, "sonnet"); ok {
		t.Error("nothing usable must report !ok")
	}
}
