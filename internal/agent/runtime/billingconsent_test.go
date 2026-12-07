package runtime

// A BYOK key failure stops the turn. The session is bound to that credential,
// so nothing — no consent card, no retry — reissues it on memcode credits;
// paying with credits is a new selection the user makes with /model.

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

// byokFailingProv always fails with ErrByokKeyFailed, counting attempts.
type byokFailingProv struct{ calls int }

func (p *byokFailingProv) Complete(context.Context, wire.Request) (wire.Response, error) {
	p.calls++
	return wire.Response{}, wire.ErrByokKeyFailed
}

func newByokSession(t *testing.T, prov *byokFailingProv) *Session {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAllowAll, io.Discard)
}

func TestByokFailureStopsTheTurnWithoutAsking(t *testing.T) {
	for _, interactive := range []bool{true, false} {
		prov := &byokFailingProv{}
		s := newByokSession(t, prov)
		asked := 0
		if interactive {
			s.SetAsker(func(context.Context, AskRequest) AskResponse {
				asked++
				return AskResponse{Answer: "Retry on credits"}
			})
		} else {
			s.SetAsker(nil)
		}
		if _, err := s.Run(context.Background(), "do the thing"); err != nil {
			t.Fatalf("byok failure must be consumed as a user-action notice, got %v", err)
		}
		if asked != 0 {
			t.Fatalf("interactive=%v: asked %d times — there is no credits-retry card", interactive, asked)
		}
		if prov.calls != 1 {
			t.Fatalf("interactive=%v: %d calls, want exactly one (no retry on other credentials)", interactive, prov.calls)
		}
	}
}
