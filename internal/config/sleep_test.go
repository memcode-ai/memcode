package config

import (
	"testing"

	"github.com/memcode-ai/memcode/internal/sleep"
)

func TestPreventSleepResolutionOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(EnvPreventSleep, "")

	// 1. Default is AC-powered operation ("ac").
	mode, src, warn := PreventSleep(nil)
	if warn != nil || mode != sleep.ModeAC || src != "default" {
		t.Fatalf("default = (%q, %q, %v), want (ac, default, nil)", mode, src, warn)
	}

	// 2. User-level prefs.json applies across projects.
	if err := SaveUserPreventSleep("always"); err != nil {
		t.Fatalf("SaveUserPreventSleep: %v", err)
	}
	mode, src, warn = PreventSleep(&Config{})
	if warn != nil || mode != sleep.ModeAlways || src != "user" {
		t.Fatalf("user prefs = (%q, %q, %v), want (always, user, nil)", mode, src, warn)
	}

	// 3. Project config.json overrides user-level prefs.
	cfg := &Config{PreventSleep: "off"}
	mode, src, warn = PreventSleep(cfg)
	if warn != nil || mode != sleep.ModeOff || src != "project" {
		t.Fatalf("project config = (%q, %q, %v), want (off, project, nil)", mode, src, warn)
	}

	// 4. MEMCODE_PREVENT_SLEEP env var overrides project and user settings.
	t.Setenv(EnvPreventSleep, "battery")
	mode, src, warn = PreventSleep(cfg)
	if warn != nil || mode != sleep.ModeAlways || src != "env" {
		t.Fatalf("env override = (%q, %q, %v), want (always, env, nil)", mode, src, warn)
	}

	// 5. Invalid value returns a clear warning and safely defaults to ModeAC.
	t.Setenv(EnvPreventSleep, "invalid-value")
	mode, src, warn = PreventSleep(cfg)
	if warn == nil || mode != sleep.ModeAC || src != "env" {
		t.Fatalf("invalid env = (%q, %q, %v), want (ac, env, non-nil warn)", mode, src, warn)
	}
}
