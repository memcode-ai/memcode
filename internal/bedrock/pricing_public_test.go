package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// bulkRow is one product of a bulk offer file.
type bulkRow struct {
	sku, model, inferenceType, usagetype, feature, unit, usd string
}

// bulkOffer renders a per-region offer file shaped exactly like the real
// Price List Bulk API files (checked against
// /offers/v1.0/aws/AmazonBedrockFoundationModels/<version>/us-east-1/index.json,
// 2026-12): products keyed by sku with attributes, terms.OnDemand keyed by sku
// then sku.offerTermCode, one priceDimension each, plus attributesList.
func bulkOffer(code, version, region string, rows []bulkRow) string {
	products := map[string]any{}
	od := map[string]any{}
	for _, r := range rows {
		attrs := map[string]string{"location": "US East (N. Virginia)", "locationType": "AWS Region", "usagetype": r.usagetype,
			"operation": "", "inferenceType": r.inferenceType, "model": r.model, "regionCode": region, "servicename": "Amazon Bedrock"}
		if r.feature != "" {
			attrs["feature"] = r.feature
		}
		products[r.sku] = map[string]any{"sku": r.sku, "productFamily": "Amazon Bedrock", "attributes": attrs}
		od[r.sku] = map[string]any{r.sku + ".JRTCKXETXF": map[string]any{
			"offerTermCode": "JRTCKXETXF", "sku": r.sku, "effectiveDate": "2026-12-01T00:00:00Z",
			"priceDimensions": map[string]any{r.sku + ".JRTCKXETXF.6YS6EN2CT7": map[string]any{
				"rateCode": r.sku + ".JRTCKXETXF.6YS6EN2CT7", "description": "test", "beginRange": "0", "endRange": "Inf",
				"unit": r.unit, "pricePerUnit": map[string]string{"USD": r.usd}, "appliesTo": []string{},
			}},
			"termAttributes": map[string]any{},
		}}
	}
	doc := map[string]any{
		"formatVersion": "v1.0", "disclaimer": "test", "offerCode": code, "version": version,
		"publicationDate": "2026-12-15T19:13:21Z", "products": products,
		"terms":          map[string]any{"OnDemand": od},
		"attributesList": map[string]any{"model": []string{"x"}},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// GetProducts-shaped items for the same rows (the Query API path).
func queryItems(rows []bulkRow, region string) []string {
	var out []string
	for _, r := range rows {
		attrs := map[string]string{"model": r.model, "inferenceType": r.inferenceType, "usagetype": r.usagetype, "regionCode": region}
		if r.feature != "" {
			attrs["feature"] = r.feature
		}
		b, _ := json.Marshal(map[string]any{
			"product": map[string]any{"attributes": attrs, "sku": r.sku},
			"terms": map[string]any{"OnDemand": map[string]any{r.sku + ".JRTCKXETXF": map[string]any{
				"priceDimensions": map[string]any{"d": map[string]any{"unit": r.unit, "pricePerUnit": map[string]string{"USD": r.usd}}},
			}}},
		})
		out = append(out, string(b))
	}
	return out
}

var fmRows = []bulkRow{
	// New-style usagetypes (Claude 4.7+): standard + global + 1h writes.
	{"A1", "Claude Opus 5.6", "Input tokens", "USE1-MP:USE1_input_tokens_standard-Units", od, "1M tokens", "4.4000000000"},
	{"A2", "Claude Opus 5.6", "Output tokens", "USE1-MP:USE1_output_tokens_standard-Units", od, "1M tokens", "22.0000000000"},
	{"A3", "Claude Opus 5.6", "Prompt cache read input tokens", "USE1-MP:USE1_cache_read_tokens_standard-Units", od, "1M tokens", "0.2200000000"},
	{"A4", "Claude Opus 5.6", "Prompt cache write input tokens", "USE1-MP:USE1_cache_write_tokens_standard-Units", od, "1M tokens", "5.5000000000"},
	{"A5", "Claude Opus 5.6", "Prompt cache write input tokens", "USE1-MP:USE1_cache_write_tokens_1h_standard-Units", od, "1M tokens", "8.8000000000"},
	{"A6", "Claude Opus 5.6", "Input tokens", "USE1-MP:USE1_input_tokens_global_standard-Units", od, "1M tokens", "4.0000000000"},
	{"A7", "Claude Opus 5.6", "Output tokens", "USE1-MP:USE1_output_tokens_global_standard-Units", od, "1M tokens", "20.0000000000"},
	{"A8", "Claude Opus 5.6", "Prompt cache write input tokens", "USE1-MP:USE1_cache_write_tokens_1h_global_standard-Units", od, "1M tokens", "8.0000000000"},
	// Long-context tier: a separate rate the flat card can't express.
	{"A9", "Claude Opus 5.6", "Input tokens", "USE1-MP:USE1_input_tokens_long_ctx_standard-Units", od, "1M tokens", "8.8000000000"},
	// Old-style usagetypes (Claude 4.6): the 1h write is "CacheWrite1h…".
	{"B1", "Claude Sonnet 4.6", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", od, "1M tokens", "3.3000000000"},
	{"B2", "Claude Sonnet 4.6", "Output tokens", "USE1-MP:USE1_OutputTokenCount-Units", od, "1M tokens", "16.5000000000"},
	{"B3", "Claude Sonnet 4.6", "Prompt cache write input tokens", "USE1-MP:USE1_CacheWriteInputTokenCount-Units", od, "1M tokens", "4.1250000000"},
	{"B4", "Claude Sonnet 4.6", "Prompt cache write input tokens", "USE1-MP:USE1_CacheWrite1hInputTokenCount-Units", od, "1M tokens", "6.6000000000"},
	{"B5", "Claude Sonnet 4.6", "Input tokens", "USE1-MP:USE1_InputTokenCount_Batch-Units", "Batch Inference", "1M tokens", "1.6500000000"},
	{"B6", "Claude Sonnet 4.6", "Input tokens", "USE1-MP:USE1_Reserved_1Month_InputTPM_Geo-Units", "Provisioned Throughput Inference", "1M TPM Hour", "0.198"},
	// Latency-optimized usagetype spelled without a hyphen.
	{"C1", "Claude 3.5 Haiku", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", od, "1M tokens", "0.8"},
	{"C2", "Claude 3.5 Haiku", "Output tokens", "USE1-MP:USE1_OutputTokenCount-Units", od, "1M tokens", "4.0"},
	{"C3", "Claude 3.5 Haiku", "Input tokens", "USE1-MP:USE1_InputTokenCount_LatencyOptimized-Units", od, "1M tokens", "1.0"},
	// Two list prices for one card (legacy "(100K)" editions): ambiguous → unpriced.
	{"D1", "Claude Instant", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", od, "1M tokens", "0.8"},
	{"D2", "Claude Instant", "Input tokens", "USE1-MP:USE1_InputTokenCount-Units", od, "1M tokens", "3.26"},
	{"D3", "Claude Instant", "Output tokens", "USE1-MP:USE1_OutputTokenCount-Units", od, "1M tokens", "2.4"},
	// Ultrafast is its own tier.
	{"E1", "Claude Opus 5.6", "Input tokens ultrafast", "USE1-MP:USE1_input_tokens_ultrafast-Units", od, "1M tokens", "30"},
}

var brRows = []bulkRow{
	{"N1", "Nova Pro", "Input tokens", "USE1-NovaPro-input-tokens", od, "1K tokens", "0.0008000000"},
	{"N2", "Nova Pro", "Output tokens", "USE1-NovaPro-output-tokens", od, "1K tokens", "0.0032000000"},
	{"N3", "Nova Pro", "Input tokens", "USE1-NovaPro-input-tokens-flex", od, "1K tokens", "0.0004"},
	{"N4", "Nova Pro", "Input tokens", "USE1-NovaPro-input-token-count-custom-model", od, "1K tokens", "0.0009"},
	{"G1", "GLM 5.3", "Input tokens", "USE1-zai.glm-5-3-mantle-input-tokens-standard", "", "1M tokens", "0.6"},
	{"G2", "GLM 5.3", "Output tokens", "USE1-zai.glm-5-3-mantle-output-tokens-standard", "", "1M tokens", "2.2"},
	{"G3", "GLM 5.3", "Input tokens", "USE1-zai.glm-5-3-mantle-input-tokens-batch", "", "1M tokens", "0.3"},
	{"X1", "Nova 2.0 Pro", "Input tokens", "USE1-Nova2.0Pro-input-token-count-cross-region-global", od, "1K tokens", "0.00125"},
	{"X2", "Nova 2.0 Pro", "Output tokens", "USE1-Nova2.0Pro-output-token-count-cross-region-global", od, "1K tokens", "0.01"},
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// bulkServer fakes pricing.us-east-1.amazonaws.com by path.
type bulkServer struct {
	mu    sync.Mutex
	files map[string]string
	hits  []string
}

func (s *bulkServer) client() *http.Client {
	return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		s.mu.Lock()
		s.hits = append(s.hits, r.URL.String())
		body, ok := s.files[r.URL.Path]
		s.mu.Unlock()
		if r.URL.Host != PublicPriceHost || r.URL.Scheme != "https" {
			return nil, fmt.Errorf("test: request left the price host: %s", r.URL)
		}
		if loc, redirect := strings.CutPrefix(body, "REDIRECT "); redirect {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {loc}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		if !ok {
			return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func newBulkServer() *bulkServer {
	return &bulkServer{files: map[string]string{
		"/offers/v1.0/aws/index.json": `{"formatVersion":"v1.0","disclaimer":"x","publicationDate":"2026-12-16T00:00:00Z","offers":{
			"AmazonBedrock":{"offerCode":"AmazonBedrock","versionIndexUrl":"/offers/v1.0/aws/AmazonBedrock/index.json","currentVersionUrl":"/offers/v1.0/aws/AmazonBedrock/current/index.json","currentRegionIndexUrl":"/offers/v1.0/aws/AmazonBedrock/current/region_index.json"},
			"AmazonBedrockFoundationModels":{"offerCode":"AmazonBedrockFoundationModels","versionIndexUrl":"/offers/v1.0/aws/AmazonBedrockFoundationModels/index.json","currentVersionUrl":"/offers/v1.0/aws/AmazonBedrockFoundationModels/current/index.json","currentRegionIndexUrl":"/offers/v1.0/aws/AmazonBedrockFoundationModels/current/region_index.json"},
			"AmazonEC2":{"offerCode":"AmazonEC2","currentRegionIndexUrl":"/offers/v1.0/aws/AmazonEC2/current/region_index.json"}}}`,
		"/offers/v1.0/aws/AmazonBedrock/current/region_index.json": `{"formatVersion":"v1.0","disclaimer":"x","publicationDate":"2026-12-11T20:40:13Z","regions":{
			"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonBedrock/20261211204013/us-east-1/index.json"},
			"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonBedrock/20261211204013/eu-west-1/index.json"}}}`,
		"/offers/v1.0/aws/AmazonBedrockFoundationModels/current/region_index.json": `{"formatVersion":"v1.0","disclaimer":"x","publicationDate":"2026-12-15T19:13:21Z","regions":{
			"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonBedrockFoundationModels/20261215191321/us-east-1/index.json"}}}`,
		"/offers/v1.0/aws/AmazonBedrock/20261211204013/us-east-1/index.json":                 bulkOffer("AmazonBedrock", "20261211204013", "us-east-1", brRows),
		"/offers/v1.0/aws/AmazonBedrockFoundationModels/20261215191321/us-east-1/index.json": bulkOffer("AmazonBedrockFoundationModels", "20261215191321", "us-east-1", fmRows),
		"/offers/v1.0/aws/AmazonBedrock/20261211204013/eu-west-1/index.json":                 bulkOffer("AmazonBedrock", "20261211204013", "eu-west-1", brRows[:2]),
	}}
}

func TestFetchPublicPrices(t *testing.T) {
	isolate(t)
	srv := newBulkServer()
	b, err := FetchPublicPrices(context.Background(), srv.client(), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	if b.Source != PriceSourcePublic || !strings.Contains(b.SourceLabel(), "AWS public price list") ||
		b.Versions["AmazonBedrock"] != "20261211204013" || b.Versions["AmazonBedrockFoundationModels"] != "20261215191321" {
		t.Fatalf("provenance = %q %q %v", b.Source, b.SourceLabel(), b.Versions)
	}
	std, ok := b.RatesFor(Model{Name: "Claude Opus 5.6"}, rcGeo)
	if !ok || !approx(std.Input, 4.4) || !approx(std.Output, 22) || !approx(std.CacheRead, 0.22) || !approx(std.CacheWrite, 5.5) || !approx(std.CacheWrite1h, 8.8) {
		t.Fatalf("Opus 5.6 geo = %+v %v (long-context / ultrafast rates must not leak in)", std, ok)
	}
	if !strings.HasPrefix(std.Source, PriceSourcePublic+" ") {
		t.Fatalf("card source = %q", std.Source)
	}
	if g, ok := b.RatesFor(Model{Name: "Claude Opus 5.6"}, rcGlobal); !ok || !approx(g.Input, 4) || !approx(g.Output, 20) || !approx(g.CacheWrite1h, 8) {
		t.Fatalf("Opus 5.6 global = %+v %v", g, ok)
	}
	if s, ok := b.RatesFor(Model{Name: "Claude Sonnet 4.6"}, rcRegion); !ok || !approx(s.CacheWrite, 4.125) || !approx(s.CacheWrite1h, 6.6) || !approx(s.Input, 3.3) {
		t.Fatalf("Sonnet 4.6 = %+v %v (old-style CacheWrite1h… must be the 1h rate, not the 5m one)", s, ok)
	}
	if h, ok := b.RatesFor(Model{Name: "Claude 3.5 Haiku"}, rcRegion); !ok || !approx(h.Input, 0.8) {
		t.Fatalf("Haiku = %+v %v (LatencyOptimized must be excluded)", h, ok)
	}
	if _, ok := b.RatesFor(Model{Name: "Claude Instant"}, rcRegion); ok {
		t.Fatal("ambiguous card (two list prices) must be unpriced")
	}
	novaRC := RouteChoice{Target: tgt("amazon.nova-pro-v1:0", KindFoundation, EndpointRuntime, "region")}
	if n, ok := b.RatesFor(Model{Name: "Nova Pro"}, novaRC); !ok || !approx(n.Input, 0.8) || !approx(n.Output, 3.2) {
		t.Fatalf("Nova Pro = %+v %v (1K→1M, flex/custom excluded)", n, ok)
	}
	if g, ok := b.RatesFor(Model{Name: "GLM 5.3"}, rcMantle); !ok || !approx(g.Input, 0.6) || !approx(g.Output, 2.2) {
		t.Fatalf("mantle GLM = %+v %v", g, ok)
	}
	if n2, ok := b.RatesFor(Model{Name: "Nova 2.0 Pro"}, RouteChoice{Target: tgt("global.amazon.nova-2-pro-v1:0", KindFoundation, EndpointRuntime, "global")}); !ok || !approx(n2.Input, 1.25) || !approx(n2.Output, 10) {
		t.Fatalf("Nova 2.0 Pro global = %+v %v (\"cross-region-global\" is the global card)", n2, ok)
	}
	if LoadPrices("us-east-1") == nil || LoadPrices("us-east-1").Source != PriceSourcePublic {
		t.Fatal("public book not cached")
	}

	// Same rows through the Query API path → the identical card set.
	q := newPriceBook("us-east-1")
	for _, it := range append(queryItems(fmRows, "us-east-1"), queryItems(brRows, "us-east-1")...) {
		q.add(it)
	}
	q.finish(PriceSourceQueryAPI, "aws-price-list", "AWS Price List API")
	if len(q.Cards) != len(b.Cards) {
		t.Fatalf("query %d cards vs public %d", len(q.Cards), len(b.Cards))
	}
	for k, qc := range q.Cards {
		pc := b.Cards[k]
		qc.Source, pc.Source = "", ""
		if qc != pc {
			t.Errorf("%s: query %+v vs public %+v", k, qc, pc)
		}
	}
}

// A region one offer doesn't cover is priced from the other; a region no
// offer covers is an error.
func TestFetchPublicPricesRegionCoverage(t *testing.T) {
	isolate(t)
	srv := newBulkServer()
	b, err := FetchPublicPrices(context.Background(), srv.client(), "eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Versions["AmazonBedrockFoundationModels"]; ok || len(b.Cards) != 1 {
		t.Fatalf("eu-west-1 = %+v", b)
	}
	if _, err := FetchPublicPrices(context.Background(), srv.client(), "ap-nowhere-1"); err == nil {
		t.Fatal("want an error for a region with no offer")
	}
}

// Every URL from the indexes must stay on https://pricing.us-east-1.amazonaws.com.
func TestFetchPublicPricesRefusesOffHostURLs(t *testing.T) {
	isolate(t)
	for name, ref := range map[string]string{
		"other host":   "https://evil.example.com/offers/v1.0/aws/AmazonBedrock/current/region_index.json",
		"plain http":   "http://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonBedrock/current/region_index.json",
		"userinfo":     "https://x@pricing.us-east-1.amazonaws.com.evil.example/r.json",
		"scheme-rel":   "//evil.example.com/r.json",
		"lookalike":    "https://pricing.us-east-1.amazonaws.com.evil.example/r.json",
		"other region": "https://pricing.eu-west-1.amazonaws.com/r.json",
	} {
		t.Run(name, func(t *testing.T) {
			srv := newBulkServer()
			idx := srv.files["/offers/v1.0/aws/index.json"]
			srv.files["/offers/v1.0/aws/index.json"] = strings.Replace(idx, `"/offers/v1.0/aws/AmazonBedrock/current/region_index.json"`, `"`+ref+`"`, 1)
			_, err := FetchPublicPrices(context.Background(), srv.client(), "us-east-1")
			if err == nil || !strings.Contains(err.Error(), "refusing") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			for _, h := range srv.hits {
				if !strings.HasPrefix(h, "https://"+PublicPriceHost+"/") {
					t.Fatalf("requested %s", h)
				}
			}
		})
	}

	// A redirect off the host is refused too.
	srv := newBulkServer()
	srv.files["/offers/v1.0/aws/AmazonBedrock/current/region_index.json"] = "REDIRECT https://evil.example.com/r.json"
	if _, err := FetchPublicPrices(context.Background(), srv.client(), "us-east-1"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("redirect err = %v", err)
	}
}

func TestPublicURL(t *testing.T) {
	if u, err := publicURL("/offers/v1.0/aws/index.json"); err != nil || u != "https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/index.json" {
		t.Fatalf("relative = %q %v", u, err)
	}
	if _, err := publicURL("https://PRICING.us-east-1.amazonaws.com/x"); err != nil {
		t.Fatalf("host case: %v", err)
	}
}

// Malformed or oversized offer files fail cleanly (previous book kept).
func TestDecodeOfferErrors(t *testing.T) {
	b := newPriceBook("us-east-1")
	for name, body := range map[string]string{
		"not json":    `{"products":`,
		"array":       `[]`,
		"no products": `{"offerCode":"x","terms":{"OnDemand":{}}}`,
	} {
		if _, err := decodeOffer(strings.NewReader(body), b); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	// Terms before products (order-independent) still join.
	body := `{"terms":{"OnDemand":{"S":{"S.T":{"priceDimensions":{"d":{"unit":"1M tokens","pricePerUnit":{"USD":"2"}}}}}},"Reserved":{"S":{}}},` +
		`"products":{"S":{"sku":"S","attributes":{"model":"M","inferenceType":"Input tokens","usagetype":"USE1-m-input","regionCode":"us-east-1"}}},"version":"v9"}`
	v, err := decodeOffer(strings.NewReader(body), b)
	if err != nil || v != "v9" || !approx(b.Cards["m"].Input, 2) {
		t.Fatalf("v=%q err=%v cards=%v", v, err, b.Cards)
	}
	cr := &capReader{r: strings.NewReader(strings.Repeat("x", 100)), n: 10}
	if _, err := io.ReadAll(cr); err != errPriceListTooLarge {
		t.Fatalf("cap err = %v", err)
	}
}

// Nova 2 names its text token rates "Text Input Token(s)" / "Text output
// token"; image/audio/video input rates never price a text card.
func TestPriceBookNova2TextRates(t *testing.T) {
	b := newPriceBook("us-east-1")
	rows := []bulkRow{
		{"T1", "Nova 2.0 Pro", "Text Input Token", "USE1-Nova2.0Pro-text-input-tokens", od, "1K tokens", "0.00125"},
		{"T2", "Nova 2.0 Pro", "Text output token", "USE1-Nova2.0Pro-text-output-tokens", od, "1K tokens", "0.01"},
		{"T3", "Nova 2.0 Pro", "Input Image Token Count", "USE1-Nova2.0Pro-input-image-token-count", od, "1K tokens", "0.5"},
		{"T4", "Nova 2.0 Pro", "Text Input Tokens Flex", "USE1-Nova2.0Pro-text-input-tokens-flex", od, "1K tokens", "0.0006"},
		{"T5", "Nova 2.0 Pro", "Text Input Tokens", "USE1-Nova2.0Pro-text-input-tokens-cross-region-global", "", "1K tokens", "0.0011"},
		{"T6", "Nova 2.0 Pro", "Text Output Tokens", "USE1-Nova2.0Pro-text-output-tokens-cross-region-global", "", "1K tokens", "0.009"},
	}
	for _, it := range queryItems(rows, "us-east-1") {
		b.add(it)
	}
	b.finish(PriceSourceQueryAPI, "aws-price-list", "")
	if c := b.Cards["nova 2.0 pro"]; !approx(c.Input, 1.25) || !approx(c.Output, 10) {
		t.Fatalf("regional = %+v", c)
	}
	if c := b.Cards["nova 2.0 pro|global"]; !approx(c.Input, 1.1) || !approx(c.Output, 9) {
		t.Fatalf("global = %+v", c)
	}
}
