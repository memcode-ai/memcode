package provider

import (
	"context"
	"testing"
)

func TestAvailablePinsCatalogFallbackIncludesQwen4Max(t *testing.T) {
	t.Setenv(EnvAPIToken, "")
	pins := AvailablePins(context.Background())
	for _, p := range pins {
		if p.Label != "qwen4-max" {
			continue
		}
		if p.Name != "Qwen4 Max" || p.Group != "Qwen" || p.Window != 1_048_576 {
			t.Fatalf("qwen4-max pin metadata = %+v", p)
		}
		return
	}
	t.Fatalf("qwen4-max missing from catalog-backed /model pins: %+v", pins)
}
