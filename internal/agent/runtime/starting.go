package runtime

import (
	"fmt"

	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/provider"
)

// SettleStartingModel moves a model the user never chose onto one they can use
// and have enabled. signedIn says the account was just consulted (info is its
// answer), which settles the question for good. It returns a line to show when
// the model changed, and the caller saves cfg. A chosen model is never touched.
func (s *Session) SettleStartingModel(cfg *config.Config, info provider.ModelsInfo, signedIn bool) string {
	if !config.UnconfirmedSeed(cfg) {
		return ""
	}
	if _, onEndpoint := s.Endpoint(); onEndpoint {
		return ""
	}
	was := s.Pin()
	m, ok := provider.StartingModel(provider.CachedPins(), signedIn && info.CreditsExhausted, s.ServingSources, was)
	if !ok {
		return ""
	}
	if m.Label == was {
		if signedIn {
			_ = config.SettleSeedPin(cfg, was, cfg.PinnedWindow, true)
		}
		return ""
	}
	s.SetPin(m.Label, m.Window)
	cfg.ExecutionBinding = nil
	_ = config.SettleSeedPin(cfg, m.Label, m.Window, signedIn)
	return fmt.Sprintf("model → %s (%s isn't enabled or available for you; /model to change)", m.Label, was)
}
