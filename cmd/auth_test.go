package cmd

import (
	"context"
	"testing"

	"github.com/memcode-ai/memcode/internal/provider"
)

// `memcode auth <source>` and `memcode auth use <source>` run the same handler,
// and attaching one source keeps the others attached.
func TestAuthBareSourceMatchesUse(t *testing.T) {
	for _, argv := range [][]string{{"codex"}, {"use", "codex"}} {
		t.Run(argv[len(argv)-1]+"/"+argv[0], func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv(provider.EnvCredentialSource, "")
			t.Setenv(provider.EnvCredentials, "claude")

			cmd := authCmd
			if argv[0] == "use" {
				cmd = authUseCmd
				argv = argv[1:]
			}
			if err := cmd.Args(cmd, argv); err != nil {
				t.Fatalf("args rejected: %v", err)
			}
			if err := cmd.RunE(cmd, argv); err != nil {
				t.Fatal(err)
			}
			got := provider.AttachedSources()
			if len(got) != 2 || got[0] != "claude" || got[1] != "codex" {
				t.Fatalf("attached = %v, want [claude codex]", got)
			}
		})
	}
	if err := useSource(context.Background(), "nope"); err == nil {
		t.Fatal("unknown source accepted")
	}
}
