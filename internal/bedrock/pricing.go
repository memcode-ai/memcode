package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	ptypes "github.com/aws/aws-sdk-go-v2/service/pricing/types"

	"github.com/memcode-ai/memcode/internal/wire"
)

// Pricing comes from the AWS Price List, through either of two fetchers that
// share one product→card mapping (addProduct):
//
//   - FetchPrices: the SigV4-signed Price List Query API (pricing:GetProducts),
//     which needs AWS credentials with that permission.
//   - FetchPublicPrices: the PUBLIC, unauthenticated Price List Bulk API
//     (https://pricing.us-east-1.amazonaws.com offer files) — same products,
//     same attributes, no credentials at all, so it also prices a session
//     authenticated only with a Bedrock API key.
//
// Service codes: AmazonBedrock (Amazon and open-weight models, incl. the
// Mantle endpoint's cards) and AmazonBedrockFoundationModels (marketplace
// models such as Claude). Only STANDARD on-demand rates are used — batch,
// flex, priority, latency-optimized, long-context, provisioned/reserved and
// customization rates never price an interactive call. A model is priced
// only when the Price List names it exactly (AWS's display name) and
// unambiguously; otherwise its calls are reported unpriced. These are list
// prices: an estimate of inference cost, not your AWS bill (credits,
// discounts and taxes apply on the invoice).

// PriceKey selects a card: model display name + routing family.
type PriceKey struct {
	Model  string `json:"model"`
	Global bool   `json:"global"`
	Mantle bool   `json:"mantle"`
}

func (k PriceKey) String() string {
	s := strings.ToLower(k.Model)
	if k.Global {
		s += "|global"
	}
	if k.Mantle {
		s += "|mantle"
	}
	return s
}

// Price book sources (PriceBook.Source).
const (
	PriceSourceQueryAPI = "aws-price-list-api"    // pricing:GetProducts (SigV4)
	PriceSourcePublic   = "aws-public-price-list" // Price List Bulk API offer files (no credentials)
)

// PriceBook is the parsed Price List for one region.
type PriceBook struct {
	Region    string                   `json:"region"`
	FetchedAt time.Time                `json:"fetched_at"`
	Cards     map[string]wire.RateCard `json:"cards"` // PriceKey.String() → card ($/M)
	// Source is PriceSourceQueryAPI or PriceSourcePublic ("" in a book cached
	// before the field existed: the Query API). Note is the human label for
	// the UI, e.g. "AWS public price list (offers 2026-12-11, 2026-12-15)".
	Source string `json:"source,omitempty"`
	Note   string `json:"note,omitempty"`
	// Versions: offer code → offer-file version, public source only.
	Versions map[string]string `json:"versions,omitempty"`

	// LongCtx marks cards (by key) whose price list also carries a long-context
	// tier that is not applied to the card.
	LongCtx map[string]bool `json:"long_ctx,omitempty"`

	conflict map[string]bool // card field keys seen with two different prices
}

// SourceLabel is the UI's provenance line for the book.
func (b *PriceBook) SourceLabel() string {
	switch {
	case b == nil:
		return ""
	case b.Note != "":
		return b.Note
	case b.Source == PriceSourcePublic:
		return "AWS public price list"
	default:
		return "AWS Price List API"
	}
}

const priceTTL = 7 * 24 * time.Hour

// priceServices are the Price List offers that price Bedrock inference.
var priceServices = []string{"AmazonBedrock", "AmazonBedrockFoundationModels"}

// PricingAPI is the Price List subset used.
type PricingAPI interface {
	GetProducts(ctx context.Context, in *pricing.GetProductsInput, optFns ...func(*pricing.Options)) (*pricing.GetProductsOutput, error)
}

func pricePath(region string) string {
	return filepath.Join(Dir(), "pricing", sanitize(region)+".json")
}

// LoadPrices returns the cached price book for region (nil when absent).
func LoadPrices(region string) *PriceBook {
	var b PriceBook
	if readJSON(pricePath(region), &b) != nil || validatePrices(&b, region) != nil {
		return nil
	}
	return &b
}

// Stale reports whether the book should be refreshed.
func (b *PriceBook) Stale() bool { return b == nil || time.Since(b.FetchedAt) > priceTTL }

func newPriceBook(region string) *PriceBook {
	return &PriceBook{Region: region, FetchedAt: time.Now().UTC(), Cards: map[string]wire.RateCard{}}
}

// FetchPrices downloads and parses the region's Bedrock price list through
// the signed Query API. On error the previous book is untouched (callers
// keep using it).
func FetchPrices(ctx context.Context, api PricingAPI, region string) (*PriceBook, error) {
	b := newPriceBook(region)
	for _, svc := range priceServices {
		p := pricing.NewGetProductsPaginator(api, &pricing.GetProductsInput{
			ServiceCode: aws.String(svc),
			Filters:     []ptypes.Filter{{Type: ptypes.FilterTypeTermMatch, Field: aws.String("regionCode"), Value: aws.String(region)}},
		})
		for p.HasMorePages() {
			pg, err := p.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("AWS Price List (%s): %w", svc, err)
			}
			for _, item := range pg.PriceList {
				b.add(item)
			}
		}
	}
	b.finish(PriceSourceQueryAPI, "aws-price-list", "AWS Price List API")
	return b, writeJSON(pricePath(region), b)
}

// finish drops ambiguous cards and stamps provenance on the book and cards.
func (b *PriceBook) finish(source, cardTag, note string) {
	for k := range b.Cards {
		if b.conflict[k] {
			delete(b.Cards, k) // two different list prices for one card: unpriced, never a guess
		}
	}
	b.conflict = nil
	b.Source, b.Note = source, note
	src := cardTag + " " + b.FetchedAt.Format("2006-01-02")
	for k, c := range b.Cards {
		c.Source = src
		c.LongContextUnpriced = b.LongCtx[k]
		b.Cards[k] = c
	}
}

// onDemandTerm is one OnDemand offer term — the same shape in a GetProducts
// item (terms.OnDemand.<sku.offer>) and in a bulk offer file
// (terms.OnDemand.<sku>.<sku.offer>).
type onDemandTerm struct {
	PriceDimensions map[string]struct {
		Unit         string            `json:"unit"`
		PricePerUnit map[string]string `json:"pricePerUnit"`
	} `json:"priceDimensions"`
}

type priceItem struct {
	Product struct {
		Attributes map[string]string `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]onDemandTerm `json:"OnDemand"`
	} `json:"terms"`
}

// add maps one GetProducts PriceList item (a JSON document).
func (b *PriceBook) add(raw string) {
	var it priceItem
	if json.Unmarshal([]byte(raw), &it) != nil {
		return
	}
	b.addProduct(it.Product.Attributes, it.Terms.OnDemand)
}

// excludedTiers are usagetype / inferenceType fragments of rates that never
// price an interactive on-demand call. long-context rates are a separate
// per-request tier the flat card can't express; folding them in would make
// the standard card nondeterministic.
var excludedTiers = []string{"batch", "flex", "priority", "latency-optimized", "latency optimized", "latencyoptimized",
	"custom-model", "provisioned", "customization", "reserved", "long_ctx", "long-ctx", "longctx", "long context", "ultrafast"}

func isLongContext(frag string) bool {
	switch frag {
	case "long_ctx", "long-ctx", "longctx", "long context":
		return true
	}
	return false
}

// oneHour matches a 1h cache-write TTL marker in a usagetype: both naming
// generations ("…_cache_write_tokens_1h_standard", "…CacheWrite1hInputTokenCount",
// "…-1h-…"), never "11h" etc.
var oneHour = regexp.MustCompile(`(^|[^0-9])1h`)

// addProduct is THE product→card mapping, shared by both fetchers: product
// attributes plus its OnDemand terms become (at most) one field of one card.
func (b *PriceBook) addProduct(a map[string]string, terms map[string]onDemandTerm) {
	if a == nil {
		return
	}
	if rc := a["regionCode"]; rc != "" && rc != b.Region {
		return
	}
	model := strings.TrimSpace(a["model"])
	usage := strings.ToLower(a["usagetype"])
	kind := strings.ToLower(strings.TrimSpace(a["inferenceType"]))
	feature := strings.ToLower(a["feature"])
	if model == "" || (feature != "" && feature != "on-demand inference") {
		return
	}
	for _, bad := range excludedTiers {
		if strings.Contains(usage, bad) || strings.Contains(kind, bad) {
			if isLongContext(bad) {
				// Not applied (the flat card cannot express a per-request
				// tier) but remembered, so estimates are marked incomplete.
				if b.LongCtx == nil {
					b.LongCtx = map[string]bool{}
				}
				b.LongCtx[PriceKey{Model: model, Global: strings.Contains(usage, "global"), Mantle: strings.Contains(usage, "mantle")}.String()] = true
			}
			return
		}
	}
	perM := -1.0
	for _, t := range terms {
		for _, d := range t.PriceDimensions {
			v, err := strconv.ParseFloat(d.PricePerUnit["USD"], 64)
			if err != nil {
				continue
			}
			switch strings.ToLower(d.Unit) {
			case "1m tokens":
				perM = v
			case "1k tokens":
				perM = v * 1000
			}
		}
	}
	if perM < 0 {
		return
	}
	key := PriceKey{Model: model, Global: strings.Contains(usage, "global"), Mantle: strings.Contains(usage, "mantle")}
	c := b.Cards[key.String()]
	var field *float64
	switch kind {
	case "input tokens", "text input tokens", "text input token": // Nova 2 names its text rates "Text …"
		field = &c.Input
	case "output tokens", "text output tokens", "text output token":
		field = &c.Output
	case "prompt cache read input tokens":
		field = &c.CacheRead
	case "prompt cache write input tokens":
		if oneHour.MatchString(usage) {
			field = &c.CacheWrite1h
		} else {
			field = &c.CacheWrite
		}
	default:
		return
	}
	if *field != 0 && math.Abs(*field-perM) > 1e-9 {
		if b.conflict == nil {
			b.conflict = map[string]bool{}
		}
		b.conflict[key.String()] = true
	}
	*field = perM
	b.Cards[key.String()] = c
}

// RatesFor returns the card for a model on a route, ok=false when the Price
// List does not price this exact model and route (→ unpriced). A card needs
// both input and output rates to count.
func (b *PriceBook) RatesFor(m Model, rc RouteChoice) (wire.RateCard, bool) {
	if b == nil {
		return wire.RateCard{}, false
	}
	// The Price List names a model either as AWS's display name ("Claude Opus
	// 5.5") or prefixed with its provider ("OpenAI GPT-6 Luna"). Both are
	// exact spellings of the SAME name; a variant ("OpenAI Daybreak Blue:
	// GPT-6 Luna") or another version never matches.
	for _, name := range []string{m.Name, strings.TrimSpace(m.Provider + " " + m.Name)} {
		key := PriceKey{Model: name, Global: rc.Target.Routing() == RoutingGlobal, Mantle: rc.Target.Endpoint == EndpointMantle}
		if c, ok := b.Cards[key.String()]; ok && c.Input != 0 && c.Output != 0 {
			return c, true
		}
	}
	return wire.RateCard{}, false
}

// ---- public Price List Bulk API (no credentials) ----

// PublicPriceHost is the only host the public fetcher talks to. Every URL the
// offer indexes hand back is resolved against it and must stay on it.
const PublicPriceHost = "pricing.us-east-1.amazonaws.com"

const (
	publicIndexPath = "/offers/v1.0/aws/index.json"
	// publicFetchTimeout bounds the whole fetch (5 small requests; the two
	// per-region offer files are ~1-2 MB each as of 2026-12).
	publicFetchTimeout = 2 * time.Minute
	// publicIndexMax / publicOfferMax cap what is read from one response —
	// far above today's sizes (index ~90 KB, offers ~1.5 MB) but bounded.
	publicIndexMax = MaxIndexJSON
	publicOfferMax = 64 << 20
)

// FetchPublicPrices builds the region's price book from the PUBLIC Price List
// Bulk API — https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/index.json
// → each service's currentRegionIndexUrl → the region's currentVersionUrl
// offer file — with no AWS credentials. It produces the same PriceBook as
// FetchPrices (same mapping, via addProduct) with Source PriceSourcePublic.
// client nil uses a default client; either way the fetch is bounded by
// publicFetchTimeout, only https://PublicPriceHost is ever requested
// (redirects included), and offer files are decoded as a stream. A service
// with no offer for the region is skipped; no offer at all is an error. On
// error the previous book is untouched (callers keep using it).
func FetchPublicPrices(ctx context.Context, client *http.Client, region string) (*PriceBook, error) {
	if region == "" {
		return nil, errors.New("AWS public price list: no region")
	}
	ctx, cancel := context.WithTimeout(ctx, publicFetchTimeout)
	defer cancel()
	hc := publicClient(client)

	var index struct {
		Offers map[string]struct {
			CurrentRegionIndexURL string `json:"currentRegionIndexUrl"`
		} `json:"offers"`
	}
	if err := getPublicJSON(ctx, hc, publicIndexPath, publicIndexMax, &index); err != nil {
		return nil, err
	}
	b := newPriceBook(region)
	b.Versions = map[string]string{}
	for _, svc := range priceServices {
		off, ok := index.Offers[svc]
		if !ok || off.CurrentRegionIndexURL == "" {
			return nil, fmt.Errorf("AWS public price list: offer index has no %s", svc)
		}
		var ri struct {
			Regions map[string]struct {
				CurrentVersionURL string `json:"currentVersionUrl"`
			} `json:"regions"`
		}
		if err := getPublicJSON(ctx, hc, off.CurrentRegionIndexURL, publicIndexMax, &ri); err != nil {
			return nil, err
		}
		reg, ok := ri.Regions[region]
		if !ok || reg.CurrentVersionURL == "" {
			continue // this offer has no products in the region
		}
		ver, err := fetchPublicOffer(ctx, hc, reg.CurrentVersionURL, b)
		if err != nil {
			return nil, fmt.Errorf("AWS public price list (%s): %w", svc, err)
		}
		b.Versions[svc] = ver
	}
	if len(b.Versions) == 0 {
		return nil, fmt.Errorf("AWS public price list: no Bedrock offer for region %s", region)
	}
	var vs []string
	for _, svc := range priceServices {
		if v := b.Versions[svc]; v != "" {
			vs = append(vs, svc+" "+v)
		}
	}
	b.finish(PriceSourcePublic, PriceSourcePublic, "AWS public price list ("+strings.Join(vs, ", ")+")")
	return b, writeJSON(pricePath(region), b)
}

// publicClient copies the caller's client (or a default one) with a bounded
// timeout and a redirect policy that never leaves https://PublicPriceHost.
func publicClient(c *http.Client) *http.Client {
	var hc http.Client
	if c != nil {
		hc = *c
	}
	if hc.Timeout == 0 || hc.Timeout > publicFetchTimeout {
		hc.Timeout = publicFetchTimeout
	}
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if _, err := publicURL(req.URL.String()); err != nil {
			return err
		}
		return nil
	}
	return &hc
}

// publicURL resolves ref (absolute or a path from an offer index) against
// https://PublicPriceHost and refuses anything that lands elsewhere.
func publicURL(ref string) (string, error) {
	base := &url.URL{Scheme: "https", Host: PublicPriceHost, Path: "/"}
	u, err := base.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("AWS public price list: bad URL %q: %w", ref, err)
	}
	if u.Scheme != "https" || !strings.EqualFold(u.Host, PublicPriceHost) || u.User != nil {
		return "", fmt.Errorf("AWS public price list: refusing URL %q (only https://%s)", ref, PublicPriceHost)
	}
	return u.String(), nil
}

// openPublic GETs ref (validated) and returns its body, capped at max bytes.
func openPublic(ctx context.Context, hc *http.Client, ref string, max int64) (io.ReadCloser, error) {
	u, err := publicURL(ref)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("AWS public price list: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("AWS public price list: GET %s: %s", u, resp.Status)
	}
	return struct {
		io.Reader
		io.Closer
	}{&capReader{r: resp.Body, n: max}, resp.Body}, nil
}

// capReader fails (rather than silently truncating) past n bytes.
type capReader struct {
	r io.Reader
	n int64
}

var errPriceListTooLarge = errors.New("AWS public price list: response exceeds the size limit")

func (c *capReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errPriceListTooLarge
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	return n, err
}

func getPublicJSON(ctx context.Context, hc *http.Client, ref string, max int64, v any) error {
	body, err := openPublic(ctx, hc, ref, max)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := json.NewDecoder(body).Decode(v); err != nil {
		return fmt.Errorf("AWS public price list: decode %s: %w", ref, err)
	}
	return nil
}

// fetchPublicOffer streams one region offer file into b and returns its
// version. The file is {"offerCode","version",…,"products":{sku:{attributes}},
// "terms":{"OnDemand":{sku:{sku.offer:{priceDimensions}}}},…}; it is walked
// token by token so only the per-sku attributes and terms are held, never the
// document.
func fetchPublicOffer(ctx context.Context, hc *http.Client, ref string, b *PriceBook) (string, error) {
	body, err := openPublic(ctx, hc, ref, publicOfferMax)
	if err != nil {
		return "", err
	}
	defer body.Close()
	return decodeOffer(body, b)
}

func decodeOffer(r io.Reader, b *PriceBook) (string, error) {
	dec := json.NewDecoder(r)
	products := map[string]map[string]string{}
	terms := map[string]map[string]onDemandTerm{}
	var version string
	if err := expectDelim(dec, '{'); err != nil {
		return "", err
	}
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return "", err
		}
		switch key {
		case "version":
			if err := dec.Decode(&version); err != nil {
				return "", err
			}
		case "products":
			err = eachEntry(dec, func(sku string) error {
				var p struct {
					Attributes map[string]string `json:"attributes"`
				}
				if err := dec.Decode(&p); err != nil {
					return err
				}
				products[sku] = p.Attributes
				return nil
			})
		case "terms":
			err = eachEntry(dec, func(termType string) error {
				if termType != "OnDemand" {
					return skipValue(dec)
				}
				return eachEntry(dec, func(sku string) error {
					var t map[string]onDemandTerm
					if err := dec.Decode(&t); err != nil {
						return err
					}
					terms[sku] = t
					return nil
				})
			})
		default:
			err = skipValue(dec)
		}
		if err != nil {
			return "", fmt.Errorf("offer %s: %w", key, err)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return "", err
	}
	if len(products) == 0 {
		return "", errors.New("offer file has no products")
	}
	// Deterministic order (the mapping flags conflicting prices either way).
	skus := make([]string, 0, len(products))
	for sku := range products {
		skus = append(skus, sku)
	}
	sort.Strings(skus)
	for _, sku := range skus {
		if t, ok := terms[sku]; ok {
			b.addProduct(products[sku], t)
		}
	}
	return version, nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("offer file: expected %q, got %v", want, tok)
	}
	return nil
}

func objectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	k, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("offer file: expected a key, got %v", tok)
	}
	return k, nil
}

// eachEntry walks an object value, calling fn for each key with the decoder
// positioned at that key's value (fn must consume it).
func eachEntry(dec *json.Decoder, fn func(key string) error) error {
	if err := expectDelim(dec, '{'); err != nil {
		return err
	}
	for dec.More() {
		k, err := objectKey(dec)
		if err != nil {
			return err
		}
		if err := fn(k); err != nil {
			return err
		}
	}
	return expectDelim(dec, '}')
}

// skipValue consumes one JSON value without materializing it.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
	}
}
