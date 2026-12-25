package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
)

// Local files are read with the file tools (which mask credentials and stay in
// the project), never through the browser. Refused before Chrome starts.
func TestBrowserNavigateRefusesLocalFiles(t *testing.T) {
	t.Setenv("CHROME_PATH", "/nonexistent")
	s := scriptSession(t)
	s.mode = permissions.ModeAllowAll
	r := s.browserNavigateTool(context.Background(), []byte(`{"url":"file:///etc/hosts"}`))
	if !r.isError || !strings.Contains(r.text(), "http") {
		t.Fatalf("want a refusal naming the allowed schemes, got %q", r.text())
	}
}
