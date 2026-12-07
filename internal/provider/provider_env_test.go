package provider

import (
	"strings"
	"testing"
)

// The CLI must work with ONLY a token: the gateway endpoint defaults to
// production and MEMCODE_API_URL is a dev override, never a requirement.
func TestAPIURLDefaultsToProduction(t *testing.T) {
	t.Setenv(EnvAPIURL, "")
	if got := APIURL(); got != DefaultAPIURL {
		t.Fatalf("APIURL() = %q, want %q", got, DefaultAPIURL)
	}
	t.Setenv(EnvAPIURL, "http://127.0.0.1:8080")
	if got := APIURL(); got != "http://127.0.0.1:8080" {
		t.Fatalf("APIURL() ignored the override: %q", got)
	}
}

func TestNewFromEnvLazyRequiresOnlyToken(t *testing.T) {
	t.Setenv(EnvAPIURL, "")
	t.Setenv(EnvAPIToken, "")
	t.Setenv(EnvEndpointURL, "") // a dev-exported endpoint must not turn the no-backend case into a success
	// A dev-exported provider key would also light up own-key mode — zero the
	// ambient sources so the no-backend case is genuinely empty.
	for _, v := range ownKeyVendors {
		t.Setenv(v.env, "")
	}
	clearBackendEnv(t) // also clears attached-subscription consent
	if NewFromEnvLazy().Connected() {
		t.Fatal("no token, no endpoint, no source must not connect")
	}
	if err := ErrNotConnected(); !strings.Contains(err.Error(), EnvAPIToken) {
		t.Fatalf("not-connected error must name %s: %v", EnvAPIToken, err)
	}
	t.Setenv(EnvAPIToken, "memcode_test")
	if !NewFromEnvLazy().Connected() {
		t.Fatal("a memcode token alone must connect")
	}
}
