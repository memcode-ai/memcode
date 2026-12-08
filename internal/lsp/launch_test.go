package lsp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/sandbox"
	"github.com/memcode-ai/memcode/internal/sandbox/sandboxtest"
)

func TestResidentLaunchRefusesWithoutSandbox(t *testing.T) {
	for _, tc := range []struct {
		name, setting, want string
		availability        sandbox.Availability
	}{
		{name: "disabled", setting: "off", want: "credential shielding is disabled", availability: sandbox.Availability{OK: true}},
		{name: "unavailable", setting: "1", want: "requires a working OS sandbox", availability: sandbox.Availability{Reason: "test unavailable"}},
		{name: "nested", setting: "1", want: "start memcode outside the other sandbox", availability: sandbox.Availability{Nested: true, Reason: "test nested"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sandbox.EnvVar, tc.setting)
			t.Cleanup(sandbox.SetProbeForTesting(tc.availability))
			m := NewManager(t.TempDir())
			t.Cleanup(m.Close)
			m.servers["go"] = serverSpec{bin: os.Args[0], env: []string{"LSP_TEST_SERVER=1"}}
			if _, ok := m.Supported("x.go"); !ok {
				t.Fatal("installed server should still be detected")
			}
			_, served, err := m.Definition(context.Background(), "x.go", 1, 1)
			if served || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("navigation: served=%v err=%v; want refusal containing %q", served, err, tc.want)
			}
			if tc.availability.Nested && !errors.Is(err, sandbox.ErrNested) {
				t.Fatalf("expected nesting cause, got %v", err)
			}
			_, served, cached := m.Diagnostics(context.Background(), "x.go")
			if served || cached != err {
				t.Fatalf("diagnostics: served=%v err=%v; want cached refusal %v", served, cached, err)
			}
		})
	}
}

func TestServerCommandRejectsMissingWrapper(t *testing.T) {
	t.Setenv(sandbox.EnvVar, "1")
	t.Cleanup(sandbox.SetProbeForTesting(sandbox.Availability{OK: true}))
	for _, ok := range []bool{false, true} {
		cmd, err := serverCommand(context.Background(), t.TempDir(), nil, os.Args[0], nil, func([]string, sandbox.Policy) (string, bool) {
			return "", ok
		})
		if cmd != nil || err == nil || !strings.Contains(err.Error(), "could not apply the sandbox") {
			t.Fatalf("wrap ok=%v: cmd=%v err=%v", ok, cmd, err)
		}
	}
}

func TestServerCommandPolicyAndEnvironment(t *testing.T) {
	t.Setenv(sandbox.EnvVar, "1")
	t.Setenv("GITHUB_TOKEN", "test-placeholder")
	t.Cleanup(sandbox.SetProbeForTesting(sandbox.Availability{OK: true}))
	root := t.TempDir()
	args := []string{"--stdio", "arg with spaces and 'quotes'"}
	cmd, err := serverCommand(context.Background(), root, []string{"AWS_SESSION_TOKEN=test-placeholder", "LSP_TEST_SERVER=1"}, os.Args[0], args, func(argv []string, p sandbox.Policy) (string, bool) {
		if len(argv) == 0 || !filepath.IsAbs(argv[0]) || !slices.Equal(argv[1:], args) {
			t.Fatalf("unexpected argv: %q", argv)
		}
		if p.Root != root || p.Mode != sandbox.ReadOnly || !p.DenyNetwork || p.Shield == nil || !p.Shield.Creds {
			t.Fatalf("unexpected LSP policy: %+v", p)
		}
		return "exit 0", true
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Dir != root || !slices.Equal(cmd.Args, []string{"/bin/sh", "-c", "exit 0"}) {
		t.Fatalf("unexpected launch: dir=%q argv=%q", cmd.Dir, cmd.Args)
	}
	if slices.ContainsFunc(cmd.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "GITHUB_TOKEN=") || strings.HasPrefix(kv, "AWS_SESSION_TOKEN=")
	}) || !slices.Contains(cmd.Env, "LSP_TEST_SERVER=1") {
		t.Fatal("wrapper environment did not preserve the stub setting or scrub credentials")
	}
}

func TestSandboxedStubRoundTrip(t *testing.T) {
	t.Setenv(sandbox.EnvVar, "1")
	sandboxtest.Require(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "x.go"), "package w\n")
	m := NewManager(root)
	t.Cleanup(m.Close)
	m.servers["go"] = serverSpec{bin: os.Args[0], languageID: "go", env: []string{"LSP_TEST_SERVER=1", "LSP_TEST_REQUIRE_MARKER=1"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defs, served, err := m.Definition(ctx, "x.go", 3, 6)
	if err != nil || !served || len(defs) != 1 {
		t.Fatalf("sandboxed definition: served=%v err=%v locations=%+v", served, err, defs)
	}
	cancel() // A subsequent consumer must reuse the resident process.
	next, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	diags, served, err := m.Diagnostics(next, "x.go")
	if err != nil || !served || len(diags) != 1 || diags[0].Message != "undefined: Foo" {
		t.Fatalf("sandboxed diagnostics: served=%v err=%v diagnostics=%+v", served, err, diags)
	}
}
