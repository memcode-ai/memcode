package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/memcode-ai/memcode/internal/sleep"
)

// EnvPreventSleep overrides configured sleep-prevention behavior for the process.
const EnvPreventSleep = "MEMCODE_PREVENT_SLEEP"

// PreventSleep resolves the effective sleep-prevention mode and its source
// ("env", "project", "user", or "default").
//
// Resolution order:
//  1. MEMCODE_PREVENT_SLEEP environment variable
//  2. Project config.json (`prevent_sleep`)
//  3. User ~/.config/memcode/prefs.json (`prevent_sleep`)
//  4. Default: sleep.ModeAC ("ac")
//
// An unrecognized setting returns sleep.ModeAC along with a non-nil warning error
// so callers can surface a diagnostic without blocking startup.
func PreventSleep(cfg *Config) (mode sleep.Mode, source string, warn error) {
	if raw := strings.TrimSpace(os.Getenv(EnvPreventSleep)); raw != "" {
		m, ok := sleep.ParseMode(raw)
		if !ok {
			return sleep.ModeAC, "env", fmt.Errorf("%s=%q is not valid (expected ac, always, or off); defaulting to ac", EnvPreventSleep, raw)
		}
		return m, "env", nil
	}
	if cfg != nil && strings.TrimSpace(cfg.PreventSleep) != "" {
		m, ok := sleep.ParseMode(cfg.PreventSleep)
		if !ok {
			return sleep.ModeAC, "project", fmt.Errorf("prevent_sleep=%q in project config is not valid (expected ac, always, or off); defaulting to ac", cfg.PreventSleep)
		}
		return m, "project", nil
	}
	if p := loadUserPrefs(); strings.TrimSpace(p.PreventSleep) != "" {
		m, ok := sleep.ParseMode(p.PreventSleep)
		if !ok {
			return sleep.ModeAC, "user", fmt.Errorf("prevent_sleep=%q in user prefs is not valid (expected ac, always, or off); defaulting to ac", p.PreventSleep)
		}
		return m, "user", nil
	}
	return sleep.ModeAC, "default", nil
}

// SaveUserPreventSleep persists the user-level sleep-prevention mode ("" clears it
// back to default). Other user-level settings are preserved.
func SaveUserPreventSleep(mode string) error {
	p := loadUserPrefs()
	p.PreventSleep = strings.TrimSpace(mode)
	return writeUserPrefs(p)
}
