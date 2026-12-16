package llm

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// A Bedrock call with no AWS Price List card is reported unpriced: tokens
// counted, $0 billed, never a catalog default dressed up as a bill.
func TestLedgerUnpricedRecordsZero(t *testing.T) {
	l := newLedger()
	r := wire.Response{Model: "claude-opus-5-5", Backend: "bedrock:dev", InputTokens: 10_000, OutputTokens: 2_000, Unpriced: true}
	if usd := l.record("opus", MainLoop, r, time.Second); usd != 0 {
		t.Fatalf("unpriced call billed $%v", usd)
	}
	tot := l.Total()
	if tot.USD != 0 || tot.Unpriced != 1 || tot.In != 10_000 || tot.Out != 2_000 || tot.Calls != 1 {
		t.Fatalf("total = %+v", tot)
	}
	if l.ByPurpose()[MainLoop].Unpriced != 1 {
		t.Fatal("per-purpose Unpriced not counted")
	}
	b := l.ByBackend()["bedrock:dev"]
	if b.USD != 0 || b.InUSD != 0 || b.OutUSD != 0 || b.Calls != 1 {
		t.Fatalf("backend = %+v", b)
	}
	// The same call priced at the catalog card would NOT be zero.
	if catalog.CostUSD("claude-opus-5-5", 10_000, 2_000, 0, 0) == 0 {
		t.Skip("catalog has no price for claude-opus-5-5; the zero above proves nothing")
	}
}

// Rates on the response (the AWS list price for the exact target) override
// the catalog card, including the 1h cache-write split.
func TestLedgerRatesOverrideCatalog(t *testing.T) {
	l := newLedger()
	card := wire.RateCard{Input: 4.5, Output: 22.5, CacheRead: 0.45, CacheWrite: 5.625, CacheWrite1h: 9, Source: "aws-price-list 2026-12-16"}
	r := wire.Response{Model: "claude-opus-5-5", Backend: "bedrock:dev", InputTokens: 1_000_000, OutputTokens: 100_000,
		CacheReadTokens: 2_000_000, CacheWriteTokens: 400_000, CacheWrite1hTokens: 100_000, Rates: &card}
	want := 4.5 + 2.25 + 0.9 + 0.3*5.625 + 0.1*9
	usd := l.record("opus", MainLoop, r, time.Second)
	if math.Abs(usd-want) > 1e-9 {
		t.Fatalf("usd = %v, want %v (Rates must override the catalog card)", usd, want)
	}
	if catalogUSD := catalog.CostUSD("claude-opus-5-5", 1_000_000, 100_000, 2_000_000, 400_000); math.Abs(catalogUSD-usd) < 1e-9 {
		t.Log("catalog and AWS cards coincide; override not distinguishable")
	}
	tot := l.Total()
	if tot.Unpriced != 0 || math.Abs(tot.USD-want) > 1e-9 {
		t.Fatalf("total = %+v", tot)
	}
	b := l.ByBackend()["bedrock:dev"]
	if math.Abs(b.InUSD-4.5) > 1e-9 || math.Abs(b.OutUSD-2.25) > 1e-9 || math.Abs(b.CacheReadUSD-0.9) > 1e-9 {
		t.Fatalf("per-component = %+v", b)
	}

	// The per-component breakdown prices 1h writes at the 1h rate and sums to USD.
	if math.Abs(b.CacheWriteUSD-(0.3*5.625+0.1*9)) > 1e-9 || math.Abs(b.InUSD+b.OutUSD+b.CacheReadUSD+b.CacheWriteUSD-b.USD) > 1e-9 {
		t.Fatalf("cache-write breakdown = %v (USD %v)", b.CacheWriteUSD, b.USD)
	}
	// Unpriced wins over a stray card.
	r2 := r
	r2.Unpriced = true
	if usd := l.record("opus", MainLoop, r2, time.Second); usd != 0 {
		t.Fatalf("Unpriced with Rates billed $%v", usd)
	}
}

// attemptProv replays one scripted (response, error) per call, the shape a
// native adapter returns for each attempt (partial usage alongside an error).
type attemptProv struct {
	steps []attemptStep
	calls int
}

type attemptStep struct {
	resp wire.Response
	err  error
	emit string // text streamed before returning (blocks Runner retries)
}

func (p *attemptProv) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	return p.Stream(ctx, r, wire.StreamHandler{})
}

func (p *attemptProv) Stream(_ context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	s := p.steps[min(p.calls, len(p.steps)-1)]
	p.calls++
	if s.emit != "" && h.Text != nil {
		h.Text(s.emit)
	}
	resp := s.resp
	if resp.Model == "" {
		resp.Model = r.Pin
	}
	if s.err == nil && len(resp.Blocks) == 0 {
		resp.Blocks = []wire.Block{wire.TextBlock("ok")}
		resp.StopReason = "end_turn"
	}
	return resp, s.err
}

func (p *attemptProv) Endpoint() (provider.Endpoint, bool) { return provider.Endpoint{}, false }

func attemptRunner(p *attemptProv) (*Runner, *[]UsageRecord) {
	r := NewRunner(p)
	r.sel.fetch = func(context.Context) (provider.ModelsInfo, error) { return prodInfo(nil), nil }
	r.SetPin("glm-5p2")
	var recs []UsageRecord
	r.Ledger().SetUsageSink(func(u UsageRecord) { recs = append(recs, u) })
	return r, &recs
}

// The ledger's failed/retried-attempt policy: each attempt is metered once;
// a failed attempt is metered only when the vendor reported usage for it;
// a retry never re-counts an earlier attempt.
func TestLedgerFailedAndRetriedAttempts(t *testing.T) {
	transient := errors.New("lane http 500: boom")
	card := &wire.RateCard{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25, CacheWrite1h: 2}
	cases := []struct {
		name      string
		steps     []attemptStep
		stream    bool
		wantErr   bool
		wantCalls int
		wantIn    int // ledger totals
		wantOut   int
		wantRecs  int // usage records (one per attempt, metered or not)
		wantUSD   float64
	}{
		{"failed attempt with no reported usage, retry succeeds: only the retry counts",
			[]attemptStep{{err: transient}, {resp: wire.Response{InputTokens: 100, OutputTokens: 10, Rates: card}}},
			false, false, 2, 100, 10, 2, (100*1 + 10*2) / 1e6},
		{"failed attempt that reported usage, retry succeeds: both counted, once each",
			[]attemptStep{{resp: wire.Response{InputTokens: 100, CacheReadTokens: 50, Rates: card}, err: transient},
				{resp: wire.Response{InputTokens: 100, CacheReadTokens: 50, OutputTokens: 10, Rates: card}}},
			false, false, 2, 200, 10, 2, (200*1 + 100*0.1 + 10*2) / 1e6},
		{"error after partial streamed output: never retried, reported usage counted once",
			[]attemptStep{{resp: wire.Response{InputTokens: 300, OutputTokens: 40, CacheWriteTokens: 100, CacheWrite1hTokens: 60, Rates: card}, err: transient, emit: "partial"}},
			true, true, 1, 300, 40, 1, (300*1 + 40*2 + 40*1.25 + 60*2) / 1e6},
		{"cancelled mid-stream with reported usage: counted once",
			[]attemptStep{{resp: wire.Response{InputTokens: 70, OutputTokens: 1, Rates: card}, err: context.Canceled, emit: "x"}},
			true, true, 1, 70, 1, 1, (70*1 + 1*2) / 1e6},
		{"every attempt fails without usage: nothing metered",
			[]attemptStep{{err: transient}},
			false, true, 1 + len(sameModelRetryDelays), 0, 0, 1 + len(sameModelRetryDelays), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &attemptProv{steps: tc.steps}
			r, recs := attemptRunner(p)
			var err error
			if tc.stream {
				_, err = r.Stream(context.Background(), MainLoop, userReq("hi"), wire.StreamHandler{Text: func(string) {}})
			} else {
				_, err = r.Complete(context.Background(), MainLoop, userReq("hi"))
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if p.calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", p.calls, tc.wantCalls)
			}
			tot := r.Ledger().Total()
			if tot.In != tc.wantIn || tot.Out != tc.wantOut {
				t.Fatalf("ledger in/out = %d/%d, want %d/%d (%+v)", tot.In, tot.Out, tc.wantIn, tc.wantOut, tot)
			}
			if math.Abs(tot.USD-tc.wantUSD) > 1e-12 {
				t.Fatalf("USD = %v, want %v", tot.USD, tc.wantUSD)
			}
			if len(*recs) != tc.wantRecs {
				t.Fatalf("records = %d, want %d", len(*recs), tc.wantRecs)
			}
			var sumIn int
			for _, rec := range *recs {
				sumIn += rec.Input
			}
			if sumIn != tc.wantIn {
				t.Fatalf("records' input sum = %d, want %d (no double counting across records)", sumIn, tc.wantIn)
			}
		})
	}
}

// A failed attempt that reported only native web searches (no tokens) still
// bills its per-request search fees, so it is metered.
func TestLedgerSearchOnlyFailureIsMetered(t *testing.T) {
	if !hasUsage(wire.Response{SearchCount: 1}) {
		t.Fatal("a reported search is billed usage")
	}
	if hasUsage(wire.Response{Model: "m", Backend: "bedrock:dev"}) {
		t.Fatal("tags alone are not usage")
	}
}
