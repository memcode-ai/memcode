package llm

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// usageFailProv fails the first `fails` calls with an infrastructure error that
// still carries billed partial usage, then succeeds.
type usageFailProv struct {
	scriptedProv
	fails int
	calls int
}

func (p *usageFailProv) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.calls++
	if p.calls <= p.fails {
		return wire.Response{Model: r.Pin, Backend: "anthropic", InputTokens: 300, OutputTokens: 7},
			errors.New("lane http 500: boom")
	}
	return wire.Response{StopReason: "end_turn", Model: r.Pin, Backend: "anthropic",
		InputTokens: 1000, CacheReadTokens: 4000, OutputTokens: 50, ReasoningTokens: 20}, nil
}

func (p *usageFailProv) Stream(ctx context.Context, r wire.Request, h wire.StreamHandler) (wire.Response, error) {
	if h.Text != nil && p.calls >= p.fails {
		h.Text("x") // only the successful attempt emits
	}
	return p.Complete(ctx, r)
}

type recSink struct {
	mu   sync.Mutex
	recs []UsageRecord
}

func (s *recSink) add(r UsageRecord) { s.mu.Lock(); s.recs = append(s.recs, r); s.mu.Unlock() }

// Every attempt of a recovered call is metered exactly once: the retried
// attempt's partial usage was billed and must reach the ledger (it used to be
// discarded with the failed attempt's response), and the success is not
// recorded twice.
func TestEveryRetryAttemptMeteredOnce(t *testing.T) {
	for _, stream := range []bool{false, true} {
		p := &usageFailProv{fails: 1}
		r := pinnedRunner(&p.scriptedProv, prodInfo(nil), "glm-5p2")
		r.prov = p
		sink := &recSink{}
		r.Ledger().SetUsageSink(sink.add)
		var err error
		if stream {
			_, err = r.Stream(context.Background(), MainLoop, userReq("hi"), wire.StreamHandler{Text: func(string) {}})
		} else {
			_, err = r.Complete(context.Background(), MainLoop, userReq("hi"))
		}
		if err != nil {
			t.Fatalf("stream=%v: recovery must rescue: %v", stream, err)
		}
		tot := r.Ledger().Total()
		if tot.Calls != 2 || tot.In != 1300 || tot.Out != 57 || tot.CacheRead != 4000 {
			t.Fatalf("stream=%v: ledger = %+v, want both attempts once (calls 2, in 1300, out 57)", stream, tot)
		}
		if len(sink.recs) != 2 {
			t.Fatalf("stream=%v: %d usage records, want 2", stream, len(sink.recs))
		}
		if a, b := sink.recs[0], sink.recs[1]; a.Attempt != 1 || a.Status != "retried" || b.Attempt != 2 || b.Status != "ok" {
			t.Fatalf("stream=%v: records = %+v / %+v", stream, a, b)
		}
		// session totals equal the sum of the per-request records
		var in, out, cr int
		for _, rec := range sink.recs {
			in, out, cr = in+rec.Input, out+rec.Output, cr+rec.CacheRead
		}
		if in != tot.In || out != tot.Out || cr != tot.CacheRead {
			t.Fatalf("stream=%v: records sum (%d,%d,%d) != ledger %+v", stream, in, out, cr, tot)
		}
	}
}

// A failed attempt with nothing billed yields a record (status, attempt) but
// no ledger entry.
func TestUsagelessAttemptRecordedNotCounted(t *testing.T) {
	p := &partialUsageProv{withUsage: false}
	r := NewRunner(p)
	sink := &recSink{}
	r.Ledger().SetUsageSink(sink.add)
	_, _ = r.Complete(context.Background(), MainLoop, userReq("hi"))
	if r.Ledger().Total().Calls != 0 {
		t.Fatal("usageless failure must not be counted")
	}
	if len(sink.recs) != 1 || sink.recs[0].UsageSource != UsageNone || sink.recs[0].Status != "error" {
		t.Fatalf("records = %+v", sink.recs)
	}
}

// Reasoning tokens are a subset of output: recorded separately, never added
// to Out.
func TestReasoningTokensNotDoubleCounted(t *testing.T) {
	l := newLedger()
	l.record("m", MainLoop, wire.Response{Backend: "openai", InputTokens: 10, OutputTokens: 100, ReasoningTokens: 60}, 0)
	tot := l.Total()
	if tot.Out != 100 || tot.Reasoning != 60 {
		t.Fatalf("Out=%d Reasoning=%d, want 100/60", tot.Out, tot.Reasoning)
	}
}

// A fork records into the shared ledger AND its own, and never into the
// parent's own ledger; records carry parent/child agent ids.
func TestForkOwnLedgerAndAgentIDs(t *testing.T) {
	p := &scriptedProv{}
	parent := pinnedRunner(p, prodInfo(nil), "sonnet")
	sink := &recSink{}
	parent.Ledger().SetUsageSink(sink.add)
	child := parent.Fork()
	if _, err := parent.Complete(context.Background(), MainLoop, userReq("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Complete(context.Background(), Explore, userReq("b")); err != nil {
		t.Fatal(err)
	}
	if got := parent.Ledger().Total().Calls; got != 2 {
		t.Fatalf("shared calls = %d, want 2", got)
	}
	if got := parent.OwnLedger().Total().Calls; got != 1 {
		t.Fatalf("parent own calls = %d, want 1", got)
	}
	if got := child.OwnLedger().Total().Calls; got != 1 {
		t.Fatalf("child own calls = %d, want 1", got)
	}
	if !child.IsFork() || parent.IsFork() {
		t.Fatal("IsFork wrong")
	}
	if len(sink.recs) != 2 || sink.recs[1].ParentAgent != parent.AgentID() || sink.recs[1].Agent != child.AgentID() ||
		sink.recs[1].Purpose != string(Explore) {
		t.Fatalf("records = %+v", sink.recs)
	}
}

// Snapshot/Since isolates one window of a reused runner's own usage.
func TestLedgerSnapshotSince(t *testing.T) {
	l := newLedger()
	l.record("m", MainLoop, wire.Response{Backend: "x", InputTokens: 5, OutputTokens: 5}, 0)
	base := l.Snapshot()
	l.record("m", MainLoop, wire.Response{Backend: "x", InputTokens: 7, OutputTokens: 3, CacheReadTokens: 2}, 0)
	d := l.Snapshot().Since(base)
	if d.Total.Calls != 1 || d.Total.In != 7 || d.Total.CacheRead != 2 || d.ByBackend["x"].In != 7 {
		t.Fatalf("since = %+v", d)
	}
}
