package cmd

import (
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/sandbox"
)

// The autonomy report states the sandbox agent commands ACTUALLY run under
// (the shared probe), and never claims containment the host cannot apply.
// It used to say "hardened (bwrap)" whenever bwrap was installed, for a
// runner that never executed inside it.
func TestDescribeSandboxNeverOverclaims(t *testing.T) {
	if got := describeSandbox(sandbox.Availability{Backend: "seatbelt", OK: true}); !strings.Contains(got, "contained (seatbelt)") {
		t.Errorf("available: %q", got)
	}
	for _, a := range []sandbox.Availability{
		{Backend: "seatbelt", Nested: true, Reason: "inside another sandbox"},
		{Backend: "bwrap", Reason: "bubblewrap cannot create namespaces here"},
		{Reason: "bubblewrap (bwrap) is not installed"},
	} {
		got := describeSandbox(a)
		if strings.Contains(got, "contained") || strings.Contains(got, "hardened") || !strings.Contains(got, a.Reason) {
			t.Errorf("%+v → %q: must not claim containment, and must say why", a, got)
		}
	}
}
