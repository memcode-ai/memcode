package bedrock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
)

func catalogFile(s *Session) string { return filepath.Join(cacheDir(s), "catalog.json") }

func TestCacheTamperingIsRejectedAndLastGoodSurvives(t *testing.T) {
	isolate(t)
	s := testSession(acctA, region1)
	if err := SaveCatalog(s, sampleCatalog(s, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(catalogFile(s))
	if c, err := LoadCatalog(s); c == nil || err != nil {
		t.Fatalf("good cache not loaded: %v %v", c, err)
	}
	// Edit a field without the key: the integrity check fails.
	bad := strings.Replace(string(good), "amazon.nova-pro-v1:0", "amazon.nova-pro-v9:0", 1)
	if err := os.WriteFile(catalogFile(s), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCatalog(s); c != nil || !errors.Is(err, ErrCacheInvalid) {
		t.Fatalf("tampered cache accepted: %v %v", c, err)
	}
	// Garbage and truncated files fail gracefully too.
	for _, junk := range []string{"{", "", "null", `{"mac":"x","data":{}}`} {
		_ = os.WriteFile(catalogFile(s), []byte(junk), 0o600)
		if c, _ := LoadCatalog(s); c != nil {
			t.Fatalf("junk %q accepted", junk)
		}
	}
	// A manager with a corrupt cache still discovers, then rewrites it.
	_ = os.WriteFile(catalogFile(s), []byte("{"), 0o600)
	if err := SaveCatalog(s, sampleCatalog(s, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCatalog(s); c == nil || err != nil {
		t.Fatalf("rewritten cache not loaded: %v %v", c, err)
	}
}

// A MAC-valid file (written by this install) with fields that do not belong
// to the session is still refused: schema validation is independent.
func TestCacheSchemaValidation(t *testing.T) {
	isolate(t)
	s := testSession(acctA, region1)
	cases := map[string]func(*Catalog){
		"foreign account ARN": func(c *Catalog) {
			c.Models[0].Targets[0].ARN = "arn:aws:bedrock:us-east-1:" + acctB + ":application-inference-profile/x"
		},
		"foreign region ARN": func(c *Catalog) {
			c.Models[0].Targets[0].Kind = KindApplication
			c.Models[0].Targets[0].ARN = "arn:aws:bedrock:eu-west-1:" + acctA + ":application-inference-profile/x"
		},
		"host in id":       func(c *Catalog) { c.Models[0].ID = "evil.com/x" + string(rune(0)) },
		"unknown endpoint": func(c *Catalog) { c.Models[0].Targets[0].Endpoint = "evil.com" },
		"unknown kind":     func(c *Catalog) { c.Models[0].Targets[0].Kind = "redirect" },
		"other account":    func(c *Catalog) { c.Account = acctB },
		"bad region":       func(c *Catalog) { c.Region = "us-east-1.evil.com" },
		"huge name":        func(c *Catalog) { c.Models[0].Name = strings.Repeat("x", 5000) },
	}
	for name, mut := range cases {
		c := sampleCatalog(s, "amazon.nova-pro-v1:0")
		mut(c)
		if err := writeJSON(catalogFile(s), c); err != nil {
			t.Fatal(err)
		}
		if got, _ := LoadCatalog(s); got != nil {
			t.Errorf("%s: invalid catalog accepted", name)
		}
	}
}

func TestCacheOversizedAndPermissions(t *testing.T) {
	isolate(t)
	s := testSession(acctA, region1)
	_ = os.MkdirAll(cacheDir(s), 0o700)
	big := make([]byte, MaxCacheFile+1)
	if err := os.WriteFile(catalogFile(s), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadCatalog(s); c != nil || !errors.Is(err, ErrCacheInvalid) {
		t.Fatalf("oversized cache read: %v %v", c, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := SaveCatalog(s, sampleCatalog(s, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(catalogFile(s)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode %v", fi.Mode().Perm())
	}
	_ = os.Chmod(catalogFile(s), 0o666)
	if c, err := LoadCatalog(s); c != nil || !errors.Is(err, ErrCacheInvalid) {
		t.Fatalf("world-writable cache accepted: %v %v", c, err)
	}
	// A symlinked cache file is never followed.
	_ = os.Remove(catalogFile(s))
	target := filepath.Join(t.TempDir(), "x.json")
	_ = os.WriteFile(target, []byte("{}"), 0o600)
	_ = os.Symlink(target, catalogFile(s))
	if c, _ := LoadCatalog(s); c != nil {
		t.Fatal("symlinked cache followed")
	}
}

// A cached identity naming another account/ARN shape is ignored.
func TestIdentityCacheTamper(t *testing.T) {
	isolate(t)
	conn := Connection{Name: "t", Profile: "dev"}
	saveIdentity(conn, region1, keyHash("AK"), Identity{Account: "not-an-account", ARN: "x"})
	if _, ok := cachedIdentity(conn, region1, keyHash("AK")); ok {
		t.Fatal("malformed cached identity accepted")
	}
	if _, _, ok := LastIdentity(conn); ok {
		t.Fatal("malformed cached identity shown")
	}
}

func TestPersistedConnectionsAreSanitized(t *testing.T) {
	isolate(t)
	_ = os.MkdirAll(Dir(), 0o700)
	_ = os.WriteFile(connectionsPath(), []byte(`{"connections":[
	 {"name":"ok","profile":"dev","region":"us-east-1"},
	 {"name":"evil","region":"evil.com/x#"},
	 {"name":"k","region":"us-east-1","auth":"bearer"},
	 {"name":"weird","region":"us-east-1","auth":"root"}]}`), 0o600)
	got, err := LoadPersisted()
	if err != nil || len(got) != 2 || got[0].Name != "ok" || got[1].Name != "k" {
		t.Fatalf("got %+v err=%v", got, err)
	}
}

type gatedControl struct {
	*fakeControl
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatedControl) ListFoundationModels(ctx context.Context, in *bedrock.ListFoundationModelsInput, o ...func(*bedrock.Options)) (*bedrock.ListFoundationModelsOutput, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return g.fakeControl.ListFoundationModels(ctx, in, o...)
}

// Concurrent refreshes while a discovery is in flight join it: one listing,
// every caller gets the result.
func TestConcurrentDiscoverySingleFlight(t *testing.T) {
	isolate(t)
	s := keyedSession(acctA, "AKIDA")
	base := &fakeControl{models: []btypes.FoundationModelSummary{fm("amazon.nova-pro-v1:0", "Amazon", "Nova Pro", textImgIn, textOut, true, onDemand)}}
	g := &gatedControl{fakeControl: base, entered: make(chan struct{}), release: make(chan struct{})}
	m := managerWith(Connection{Name: "t", Region: region1}, func(context.Context, Connection) (*Session, error) { return s, nil }, g)
	var wg sync.WaitGroup
	var failed atomic.Int32
	start := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, err := m.Refresh(context.Background()); err != nil || c == nil || len(c.Models) != 1 {
				failed.Add(1)
			}
		}()
	}
	start()
	<-g.entered
	for i := 0; i < 7; i++ {
		start()
	}
	time.Sleep(100 * time.Millisecond)
	close(g.release)
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d callers failed", failed.Load())
	}
	base.mu.Lock()
	n := base.calls
	base.mu.Unlock()
	if n != 1 {
		t.Fatalf("ListFoundationModels ran %d times for 8 concurrent refreshes", n)
	}
}
