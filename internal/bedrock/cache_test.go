package bedrock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func sampleCatalog(s *Session, ids ...string) *Catalog {
	c := &Catalog{Version: catalogVersion, Account: s.Identity.Account, Region: s.Region, Principal: s.CredentialID(), FetchedAt: time.Now().UTC()}
	for _, id := range ids {
		c.Models = append(c.Models, Model{ID: id, BaseID: id, Name: id, Targets: []Target{tgt(id, KindFoundation, EndpointRuntime, "region")}})
	}
	return c
}

func TestCatalogPartitioning(t *testing.T) {
	isolate(t)
	a := testSession(acctA, region1)
	if c, err := LoadCatalog(a); c != nil || err != nil {
		t.Fatalf("empty cache: %v %v", c, err)
	}
	if err := SaveCatalog(a, sampleCatalog(a, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCatalog(a); err != nil || c == nil || len(c.Models) != 1 {
		t.Fatalf("same partition: %v %v", c, err)
	}

	// Another principal in the SAME account and region sees nothing.
	b := testSession(acctA, region1)
	b.Identity.ARN = "arn:aws:sts::" + acctA + ":assumed-role/other/me"
	if c, _ := LoadCatalog(b); c != nil {
		t.Fatal("catalog saved under principal A returned for principal B")
	}
	// Another account and another region likewise.
	if c, _ := LoadCatalog(testSession(acctB, region1)); c != nil {
		t.Fatal("other account saw the catalog")
	}
	if c, _ := LoadCatalog(testSession(acctA, "us-west-2")); c != nil {
		t.Fatal("other region saw the catalog")
	}
	// A bearer-token principal is its own partition.
	bt := testSession("", region1)
	bt.Bearer = "ABSK-test"
	if c, _ := LoadCatalog(bt); c != nil {
		t.Fatal("bearer session saw a SigV4 partition")
	}

	// Even a file planted in A's directory with a different principal is refused.
	planted := sampleCatalog(b, "x")
	if err := writeJSON(filepath.Join(cacheDir(a), "catalog.json"), planted); err != nil {
		t.Fatal(err)
	}
	if c, _ := LoadCatalog(a); c != nil {
		t.Fatal("snapshot with a foreign principal was returned")
	}

	// Access books are partitioned the same way.
	book := LoadAccess(a)
	book.RecordSuccess("amazon.nova-pro-v1:0", rcRegion, Verified{Tools: Yes})
	if err := SaveAccess(a, book); err != nil {
		t.Fatal(err)
	}
	if got := LoadAccess(a).Models["amazon.nova-pro-v1:0"]; got.State != StateVerified {
		t.Fatalf("access reload: %+v", got)
	}
	if got := LoadAccess(b).Models; len(got) != 0 {
		t.Fatalf("access leaked across principals: %v", got)
	}

	if err := ClearCaches(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(Dir(), "cache")); !os.IsNotExist(err) {
		t.Fatal("ClearCaches left the cache dir")
	}
}

func TestCredentialID(t *testing.T) {
	a := testSession(acctA, region1)
	if a.CredentialID() != "aws:"+acctA+":arn:aws:iam::"+acctA+":user/tester" {
		t.Fatalf("SigV4 id = %s", a.CredentialID())
	}
	b := testSession("", region1)
	b.Bearer = "secret-key"
	id := b.CredentialID()
	if len(id) != len("bedrock-key:")+16 || id == "bedrock-key:secret-key" {
		t.Fatalf("bearer id must be a fingerprint: %s", id)
	}
	b.Bearer = "other"
	if b.CredentialID() == id {
		t.Fatal("different keys share an id")
	}
}

// managerWith builds a Manager whose every AWS dependency is a fake.
func managerWith(conn Connection, open func(context.Context, Connection) (*Session, error), ctl ControlAPI) *Manager {
	m := NewManager(conn)
	m.opener = open
	m.control = func(aws.Config) ControlAPI { return ctl }
	m.quotas = func(aws.Config) QuotaAPI { return &fakeQuotas{} }
	m.meta = func(aws.Config) MetadataAPI { return &fakeMeta{err: errors.New("offline")} }
	m.price = func(aws.Config) PricingAPI { return failPricing{} }
	m.publicPrice = func(context.Context, string) (*PriceBook, error) { return nil, errors.New("offline") }
	m.mantle = func(*Session) MantleLister { return nil } // never the network in tests
	return m
}

func TestManagerRefreshFailureKeepsCatalog(t *testing.T) {
	isolate(t)
	s := testSession(acctA, region1)
	prev := sampleCatalog(s, "amazon.nova-pro-v1:0")
	if err := SaveCatalog(s, prev); err != nil {
		t.Fatal(err)
	}
	ctl := &fakeControl{fmErr: errors.New("ServiceUnavailable")}
	m := managerWith(Connection{Name: "t", Region: region1}, func(context.Context, Connection) (*Session, error) { return s, nil }, ctl)

	if _, err := m.Session(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := m.Catalog(); c == nil || len(c.Models) != 1 {
		t.Fatalf("open did not load the cached catalog: %v", c)
	}
	got, err := m.Refresh(context.Background())
	if err == nil {
		t.Fatal("failed discovery must return its error")
	}
	if got == nil || len(got.Models) != 1 || m.Catalog() != got {
		t.Fatalf("failed refresh replaced the catalog: %v", got)
	}
	if disk, _ := LoadCatalog(s); disk == nil || len(disk.Models) != 1 {
		t.Fatal("failed refresh destroyed the saved catalog")
	}
	if !m.Serves("amazon.nova-pro-v1:0") || m.Serves("claude-opus-5-6") {
		t.Fatal("Serves")
	}
	if _, err := m.Resolve(context.Background(), "claude-opus-5-6"); !errors.Is(err, ErrNotDiscovered) {
		t.Fatalf("Resolve unknown = %v", err)
	}
	// Price refresh failure keeps the (absent) book and reports the error.
	if err := m.RefreshPrices(context.Background(), true); err == nil || m.Prices() != nil {
		t.Fatalf("RefreshPrices offline = %v", err)
	}
	if _, ok := m.Rates(Resolved{}); ok {
		t.Fatal("unpriced manager returned rates")
	}
}

func TestManagerAccountSwitchDropsCatalog(t *testing.T) {
	isolate(t)
	sa, sb := testSession(acctA, region1), testSession(acctB, region1)
	if err := SaveCatalog(sa, sampleCatalog(sa, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	cur := sa
	open := func(context.Context, Connection) (*Session, error) {
		mu.Lock()
		defer mu.Unlock()
		return cur, nil
	}
	m := managerWith(Connection{Name: "t", Region: region1}, open, &fakeControl{fmErr: errors.New("no")})
	if _, err := m.Session(context.Background()); err != nil || m.Catalog() == nil {
		t.Fatalf("A: %v", err)
	}
	res, err := m.Resolve(context.Background(), "amazon.nova-pro-v1:0")
	if err != nil {
		t.Fatal(err)
	}
	m.RecordSuccess(res, Verified{})
	if m.Access("amazon.nova-pro-v1:0").State != StateVerified || m.AccessFor(res).State != StateVerified {
		t.Fatal("RecordSuccess")
	}

	mu.Lock()
	cur = sb
	mu.Unlock()
	s, err := m.Reopen(context.Background())
	if err != nil || s.Identity.Account != acctB {
		t.Fatalf("reopen: %v", err)
	}
	if m.Catalog() != nil {
		t.Fatal("account A's catalog served after switching to account B")
	}
	if m.Access("amazon.nova-pro-v1:0").State != StateDiscovered {
		t.Fatal("account A's access state served for account B")
	}
	if m.Serves("amazon.nova-pro-v1:0") {
		t.Fatal("Serves from another account's catalog")
	}
}

func TestManagerOpenFailureThrottled(t *testing.T) {
	isolate(t)
	calls := 0
	boom := &CredentialError{Kind: "expired", Method: AuthSSO, Profile: "dev", Hint: LoginHint(AuthSSO, "dev")}
	m := managerWith(Connection{Name: "t", Region: region1}, func(context.Context, Connection) (*Session, error) {
		calls++
		return nil, boom
	}, &fakeControl{})
	for i := 0; i < 3; i++ {
		if _, err := m.Session(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("Session err = %v", err)
		}
	}
	if calls != 1 || m.LastError() != boom {
		t.Fatalf("re-open was not throttled: %d calls", calls)
	}
	if _, err := m.Reopen(context.Background()); err == nil || calls != 2 {
		t.Fatal("explicit Reopen must bypass the throttle")
	}
	if c, err := m.Refresh(context.Background()); err == nil || c != nil {
		t.Fatalf("Refresh with failing auth = %v %v", c, err)
	}
}
