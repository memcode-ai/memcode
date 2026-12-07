package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/vxui"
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

// The `memcode auth` picker uses the arrow-key selector; Escape changes nothing.
func TestAuthPickerCancelAndSelect(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(provider.EnvCredentialSource, "")
	t.Setenv(provider.EnvCredentials, "claude")
	restore := chooseFn
	defer func() { chooseFn = restore }()

	chooseFn = func(context.Context, string, []vxui.Choice, int) (int, error) { return -1, vxui.ErrChoiceCancelled }
	if err := runAuthPicker(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := provider.AttachedSources(); len(got) != 1 || got[0] != "claude" {
		t.Fatalf("cancel changed sources: %v", got)
	}

	// The selector is offered every sign-in way, under the picker's title.
	var title string
	var labels []string
	chooseFn = func(_ context.Context, ttl string, cs []vxui.Choice, _ int) (int, error) {
		title = ttl
		for _, c := range cs {
			labels = append(labels, c.Label)
		}
		return -1, vxui.ErrChoiceCancelled
	}
	if err := runAuthPicker(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(labels, "\n")
	if title != "How should memcode sign in?" || !strings.Contains(all, "Sign in to memcode") || !strings.Contains(all, "custom endpoint") {
		t.Fatalf("selector title %q / options:\n%s", title, all)
	}
}
