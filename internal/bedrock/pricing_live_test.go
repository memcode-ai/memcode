package bedrock

import (
	"context"
	"math"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
)

// Live comparison of the public Price List Bulk API book against the signed
// Query API book. Off by default: MEMCODE_PRICING_LIVE=1 (and AWS_PROFILE for
// the Query API) to run. Read-only: pricing:GetProducts plus public GETs; no
// inference.
func TestLivePublicVsQueryPrices(t *testing.T) {
	if os.Getenv("MEMCODE_PRICING_LIVE") != "1" {
		t.Skip("set MEMCODE_PRICING_LIVE=1 to compare against the live AWS Price List")
	}
	isolate(t)
	region := os.Getenv("MEMCODE_PRICING_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	start := time.Now()
	pub, err := FetchPublicPrices(ctx, nil, region)
	if err != nil {
		t.Fatalf("public: %v", err)
	}
	t.Logf("public: %d cards in %v — %s", len(pub.Cards), time.Since(start).Round(time.Millisecond), pub.SourceLabel())

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	if err != nil {
		t.Fatalf("aws config: %v", err)
	}
	start = time.Now()
	q, err := FetchPrices(ctx, pricing.NewFromConfig(cfg), region)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	t.Logf("query:  %d cards in %v", len(q.Cards), time.Since(start).Round(time.Millisecond))

	keys := map[string]bool{}
	for k := range pub.Cards {
		keys[k] = true
	}
	for k := range q.Cards {
		keys[k] = true
	}
	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	same, mismatch := 0, 0
	eq := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	for _, k := range sorted {
		p, pok := pub.Cards[k]
		c, qok := q.Cards[k]
		switch {
		case !pok:
			mismatch++
			t.Errorf("only in query: %s %+v", k, c)
		case !qok:
			mismatch++
			t.Errorf("only in public: %s %+v", k, p)
		case !eq(p.Input, c.Input) || !eq(p.Output, c.Output) || !eq(p.CacheRead, c.CacheRead) || !eq(p.CacheWrite, c.CacheWrite) || !eq(p.CacheWrite1h, c.CacheWrite1h):
			mismatch++
			t.Errorf("differs: %s public %+v query %+v", k, p, c)
		default:
			same++
		}
	}
	t.Logf("%d cards identical, %d mismatched", same, mismatch)
	for _, k := range []string{"claude opus 5.6", "claude opus 5.6|global", "claude sonnet 5.6|global", "claude sonnet 4.6", "nova pro", "nova 2.0 pro|global"} {
		t.Logf("%-26s public %+v", k, pub.Cards[k])
	}
}
