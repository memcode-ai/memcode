package bedrock

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestValidRegion(t *testing.T) {
	for _, ok := range []string{"us-east-1", "eu-central-2", "us-gov-west-1", "ap-southeast-4"} {
		if !ValidRegion(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "evil.com/x#", "a@evil.com", "us-east-1.evil.com", "us-east-1:443@evil.com#", "US-EAST-1", "us-east-1/"} {
		if ValidRegion(bad) {
			t.Errorf("%q should be invalid", bad)
		}
		if h := strings.Contains(RuntimeBase(bad), "evil"); h {
			t.Errorf("RuntimeBase(%q) leaks host: %s", bad, RuntimeBase(bad))
		}
	}
}

func TestHostAllowed(t *testing.T) {
	for u, want := range map[string]bool{
		"https://bedrock-runtime.us-east-1.amazonaws.com/model/x": true,
		"https://bedrock-mantle.us-west-2.api.aws/v1/models":      true,
		"https://evil.com/":                                     false,
		"https://bedrock-runtime.evil.com/":                     false,
		"https://bedrock-runtime.us-east-1.evil.com/":           false,
		"http://bedrock-runtime.us-east-1.amazonaws.com/":       false,
		"https://bedrock-runtime.us-east-1.amazonaws.com:8443/": false,
	} {
		p, _ := url.Parse(u)
		if hostAllowed(p) != want {
			t.Errorf("hostAllowed(%s)=%v want %v", u, !want, want)
		}
	}
}

func TestRedact(t *testing.T) {
	for _, in := range []string{
		`parse failed of process output: {"SecretAccessKey":"SECRETKEYVALUE","SessionToken":"TOKENVALUE"} garbage`,
		`x-amz-security-token:TOKENVALUE123 more`,
		`Authorization: AWS4-HMAC-SHA256 Credential=AKIAABCDEFGHIJKLMNOP/2026`,
		`Bearer abcdefghijklmnop`,
		`key AKIAABCDEFGHIJKLMNOP leaked`,
	} {
		out := Redact(in)
		for _, leak := range []string{"SECRETKEYVALUE", "TOKENVALUE", "AKIAABCDEFGHIJKLMNOP", "abcdefghijklmnop"} {
			if strings.Contains(out, leak) {
				t.Errorf("Redact(%q)=%q still contains %s", in, out, leak)
			}
		}
	}
	if got := Redact("plain AccessDenied message"); got != "plain AccessDenied message" {
		t.Errorf("benign text altered: %q", got)
	}
}

func TestBearerNeverOverridesExplicitProfile(t *testing.T) {
	isolate(t)
	t.Setenv(EnvBearerToken, "bedrock-api-key-abcdefghijkl")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	if m, _ := detectMethod(context.Background(), Connection{Name: "x", Profile: "dev", Region: region1}); m == AuthBearer {
		t.Fatal("ambient AWS_BEARER_TOKEN_BEDROCK overrode a named profile")
	}
	if m, _ := detectMethod(context.Background(), Connection{Name: "x", Region: region1}); m == AuthBearer {
		t.Fatal("ambient token overrode the default chain of a non-bearer connection")
	}
	if m, _ := detectMethod(context.Background(), Connection{Name: "k", Region: region1, Auth: AuthKindBearer}); m != AuthBearer {
		t.Fatal("an explicit bearer connection must use the key")
	}
	// Environment auto-configuration: the key is used only when nothing else was named.
	t.Setenv(EnvUseBedrock, "1")
	t.Setenv("AWS_REGION", region1)
	if c, _ := envConnection(); c.Auth != AuthKindBearer {
		t.Fatalf("env connection with only a key should be bearer: %+v", c)
	}
	t.Setenv("AWS_PROFILE", "dev")
	if c, _ := envConnection(); c.Auth != "" || c.Profile != "dev" {
		t.Fatalf("AWS_PROFILE must win over the key: %+v", c)
	}
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	if c, _ := envConnection(); c.Auth != "" {
		t.Fatalf("exported access keys must win over the key: %+v", c)
	}
}

func TestBearerConnectionWithoutKeyFailsClosed(t *testing.T) {
	isolate(t)
	t.Setenv(EnvBearerToken, "")
	_, err := Open(context.Background(), Connection{Name: "k", Region: region1, Auth: AuthKindBearer})
	var ce *CredentialError
	if !errors.As(err, &ce) {
		t.Fatalf("want a credential error, got %v", err)
	}
}

// The CLI bridge is exec'd with an argument vector — never a shell string —
// so a hostile profile name is one inert argv element (or refused) on every
// platform, including Windows where cmd.exe would treat & and quotes as syntax.
func TestBridgeArgsNeverInterpolate(t *testing.T) {
	for _, name := range []string{"dev", "my profile", "a@b.c", "team/dev"} {
		args, err := bridgeArgs(name)
		if err != nil || args[len(args)-1] != "--profile="+name {
			t.Errorf("%q: %v %v", name, args, err)
		}
	}
	for _, evil := range []string{"x; touch /tmp/pwn", "$(id)", "`id`", "a&calc", "a|b", `a"b`, "a'b", "--debug", "-x", "a\nb", "a%PATH%", "^&"} {
		if args, err := bridgeArgs(evil); err == nil {
			t.Errorf("hostile profile %q accepted: %v", evil, args)
		}
	}
	args, _ := bridgeArgs("")
	if strings.Contains(strings.Join(args, " "), "--profile") {
		t.Errorf("default chain must not name a profile: %v", args)
	}
	cmd, err := bridgeBuilder("dev").NewCommand(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Stdin != nil || cmd.Stderr != nil {
		t.Error("bridge must not attach the terminal")
	}
	if _, err := bridgeBuilder("a&b").NewCommand(context.Background()); err == nil {
		t.Error("hostile profile reached exec")
	}
}

// A model whose price list carries a long-context tier that the flat card does
// not apply is flagged, so cost estimates for huge prompts are marked
// possibly incomplete; a model without one is not.
func TestLongContextTierMarksCardIncomplete(t *testing.T) {
	b := newPriceBook(region1)
	term := map[string]onDemandTerm{"t": {PriceDimensions: map[string]struct {
		Unit         string            `json:"unit"`
		PricePerUnit map[string]string `json:"pricePerUnit"`
	}{"d": {Unit: "1M tokens", PricePerUnit: map[string]string{"USD": "4"}}}}}
	add := func(model, kind, usage string) {
		b.addProduct(map[string]string{"model": model, "inferenceType": kind, "usagetype": usage, "regionCode": region1, "feature": "On-demand Inference"}, term)
	}
	add("Long Model", "Input tokens", "USE1-MP:USE1_input_tokens_standard-Units")
	add("Long Model", "Output tokens", "USE1-MP:USE1_output_tokens_standard-Units")
	add("Long Model", "Input tokens", "USE1-MP:USE1_input_tokens_long_ctx_standard-Units")
	add("Short Model", "Input tokens", "USE1-MP:USE1_input_tokens_standard-Units")
	add("Short Model", "Output tokens", "USE1-MP:USE1_output_tokens_standard-Units")
	b.finish(PriceSourcePublic, "t", "t")
	rc := RouteChoice{Target: Target{Kind: KindFoundation, Endpoint: EndpointRuntime}}
	long, ok := b.RatesFor(Model{Name: "Long Model"}, rc)
	if !ok || !long.LongContextUnpriced || long.Input != 4 {
		t.Fatalf("long-context card not flagged: %+v ok=%v", long, ok)
	}
	if short, _ := b.RatesFor(Model{Name: "Short Model"}, rc); short.LongContextUnpriced {
		t.Fatal("card without a long-context tier was flagged")
	}
}
