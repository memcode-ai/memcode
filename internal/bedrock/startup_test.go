package bedrock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// keyedSession is testSession with the access-key fingerprint Open records.
func keyedSession(account, akid string) *Session {
	s := testSession(account, region1)
	s.Conn = Connection{Name: "t", Region: region1}
	s.Config.Credentials = credentials.NewStaticCredentialsProvider(akid, "SECRET", "")
	s.keyHash = keyHash(akid)
	return s
}

// The identity verified for an access key is reused for that same key (no
// STS call), re-verified for any other key, and never kept past IdentityTTL.
func TestIdentityCacheKeyedByAccessKey(t *testing.T) {
	isolate(t)
	conn := Connection{Name: "t", Profile: "dev"}
	id := Identity{Account: acctA, ARN: "arn:aws:iam::" + acctA + ":user/a"}
	saveIdentity(conn, region1, keyHash("AKIDONE"), id)
	if got, ok := cachedIdentity(conn, region1, keyHash("AKIDONE")); !ok || got != id {
		t.Fatalf("same key: %+v %v", got, ok)
	}
	if _, ok := cachedIdentity(conn, region1, keyHash("AKIDTWO")); ok {
		t.Fatal("a different access key reused another key's identity")
	}
	if _, ok := cachedIdentity(conn, "eu-west-1", keyHash("AKIDONE")); ok {
		t.Fatal("identity reused across regions")
	}
	if _, ok := cachedIdentity(Connection{Name: "other", Profile: "dev"}, region1, keyHash("AKIDONE")); ok {
		t.Fatal("identity reused across connections")
	}
	// Expired entries are not reused.
	m := readIdentities()
	e := m[identityKey(conn)]
	e.At = time.Now().Add(-IdentityTTL - time.Minute)
	m[identityKey(conn)] = e
	if err := writeJSON(identityPath(), m); err != nil {
		t.Fatal(err)
	}
	if _, ok := cachedIdentity(conn, region1, keyHash("AKIDONE")); ok {
		t.Fatal("expired identity reused")
	}
	// The file holds no key material: only the fingerprint.
	data, _ := os.ReadFile(identityPath())
	if strings.Contains(string(data), "AKIDONE") {
		t.Fatal("access key id written to the identity cache")
	}
	if fi, err := os.Stat(identityPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("identity cache mode = %v %v", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(filepath.Dir(identityPath())); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode = %v %v", fi.Mode().Perm(), err)
	}
}

// Concurrent callers share ONE sign-in: no repeated STS calls at start-up.
func TestSessionSingleFlight(t *testing.T) {
	isolate(t)
	var calls atomic.Int32
	release := make(chan struct{})
	m := managerWith(Connection{Name: "t", Region: region1}, func(context.Context, Connection) (*Session, error) {
		calls.Add(1)
		<-release
		return keyedSession(acctA, "AKIDA"), nil
	}, &fakeControl{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Session(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("sign-in ran %d times for 8 concurrent callers", n)
	}
}

// pinSession gives a test session the same pinned credential provider Open
// installs.
func pinSession(s *Session, akid string) {
	s.known = map[string]bool{keyHash(akid): true}
	s.Config.Credentials = pinnedCreds{inner: credentials.NewStaticCredentialsProvider(akid, "SECRET", ""), s: s}
}

func withSTS(t *testing.T, f func(aws.Config) Identity) {
	t.Helper()
	old := stsIdentity
	stsIdentity = func(_ context.Context, cfg aws.Config) (Identity, error) { return f(cfg), nil }
	t.Cleanup(func() { stsIdentity = old })
}

// Temporary credentials rotate: a new access key for the SAME principal
// (assumed-role session names change on every renewal) is accepted, verified
// once, and does not force a re-sign-in.
func TestCredentialRenewalSamePrincipal(t *testing.T) {
	isolate(t)
	s := keyedSession(acctA, "ASIAONE")
	s.Identity.ARN = "arn:aws:sts::" + acctA + ":assumed-role/Dev/aws-go-sdk-1111"
	pinSession(s, "ASIAONE")
	var sts atomic.Int32
	withSTS(t, func(aws.Config) Identity {
		sts.Add(1)
		return Identity{Account: acctA, ARN: "arn:aws:sts::" + acctA + ":assumed-role/Dev/aws-go-sdk-2222"}
	})
	renewed := pinnedCreds{inner: credentials.NewStaticCredentialsProvider("ASIATWO", "S", "T"), s: s}
	s.Config.Credentials = renewed
	if s.KeyChanged(context.Background()) {
		t.Fatal("a renewed credential for the same role was treated as a change")
	}
	if _, err := renewed.Retrieve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := sts.Load(); n != 1 {
		t.Fatalf("renewed key verified %d times, want once", n)
	}
	if got, want := s.CredentialID(), "aws:"+acctA+":assumed-role/Dev"; got != want {
		t.Fatalf("credential id %q must not carry the session name (want %q)", got, want)
	}
}

// A profile that starts resolving to another account or principal is refused,
// never signed, and the manager re-opens (re-verifies) the connection.
func TestCredentialSwitchRefusedAndReverified(t *testing.T) {
	isolate(t)
	for name, other := range map[string]Identity{
		"account":   {Account: acctB, ARN: "arn:aws:sts::" + acctB + ":assumed-role/Dev/x"},
		"principal": {Account: acctA, ARN: "arn:aws:sts::" + acctA + ":assumed-role/Admin/x"},
	} {
		t.Run(name, func(t *testing.T) {
			s := keyedSession(acctA, "ASIAONE")
			s.Identity.ARN = "arn:aws:sts::" + acctA + ":assumed-role/Dev/s"
			withSTS(t, func(aws.Config) Identity { return other })
			s.known = map[string]bool{keyHash("ASIAONE"): true}
			s.Config.Credentials = pinnedCreds{inner: credentials.NewStaticCredentialsProvider("ASIATWO", "S", "T"), s: s}
			if _, err := s.Config.Credentials.Retrieve(context.Background()); err == nil {
				t.Fatal("credentials of another principal were served")
			}
			if !s.KeyChanged(context.Background()) {
				t.Fatal("principal switch not reported")
			}
			var calls atomic.Int32
			m := managerWith(Connection{Name: "t", Region: region1}, func(context.Context, Connection) (*Session, error) {
				calls.Add(1)
				return keyedSession(acctA, "ASIATWO"), nil
			}, &fakeControl{})
			m.mu.Lock()
			m.sess = s
			m.mu.Unlock()
			if _, err := m.Session(context.Background()); err != nil || calls.Load() != 1 {
				t.Fatalf("switch not re-verified: calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}

// Start-up never blocks on the network: Prime serves the last catalog for
// the last verified identity, Resolve waits (bounded) for sign-in, and a
// sign-in as someone else discards the primed catalog.
func TestPrimeServesCachedCatalogBeforeSignIn(t *testing.T) {
	isolate(t)
	conn := Connection{Name: "t", Region: region1}
	sa := keyedSession(acctA, "AKIDA")
	if err := SaveCatalog(sa, sampleCatalog(sa, "amazon.nova-pro-v1:0")); err != nil {
		t.Fatal(err)
	}
	saveIdentity(conn, region1, sa.keyHash, sa.Identity)

	release := make(chan struct{})
	m := managerWith(conn, func(context.Context, Connection) (*Session, error) {
		<-release
		return sa, nil
	}, &fakeControl{fmErr: errors.New("must not discover: the cache is fresh")})
	m.Prime()
	if !m.Serves("amazon.nova-pro-v1:0") {
		t.Fatal("primed catalog not served before sign-in")
	}
	if len(m.DynamicModels()) != 1 {
		t.Fatal("primed models not registered for the picker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var phases []Phase
	var pmu sync.Mutex
	m.Subscribe(func() { pmu.Lock(); phases = append(phases, m.Status().Phase); pmu.Unlock() })
	m.StartAsync(ctx, cancel)

	// Resolve before sign-in finishes waits for it instead of failing.
	done := make(chan error, 1)
	go func() {
		_, err := m.Resolve(context.Background(), "amazon.nova-pro-v1:0")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Resolve returned before sign-in: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Resolve after sign-in: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for m.Status().Phase != PhaseReady && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st := m.Status(); st.Phase != PhaseReady {
		t.Fatalf("status = %+v (a fresh cache must not trigger discovery)", st)
	}

	// Another identity: the primed catalog is dropped, never served.
	m2 := managerWith(conn, func(context.Context, Connection) (*Session, error) {
		return keyedSession(acctB, "AKIDB"), nil
	}, &fakeControl{fmErr: errors.New("offline")})
	m2.Prime()
	if !m2.Serves("amazon.nova-pro-v1:0") {
		t.Fatal("prime")
	}
	if _, err := m2.Session(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m2.Serves("amazon.nova-pro-v1:0") {
		t.Fatal("account A's primed catalog served after signing in as account B")
	}
}

// A stale catalog is refreshed in the background; a failed refresh keeps the
// last good catalog and reports the error in Status.
func TestStartRefreshesStaleCatalogKeepsLastGood(t *testing.T) {
	isolate(t)
	conn := Connection{Name: "t", Region: region1}
	sa := keyedSession(acctA, "AKIDA")
	old := sampleCatalog(sa, "amazon.nova-pro-v1:0")
	old.FetchedAt = time.Now().Add(-CatalogTTL - time.Hour)
	if err := SaveCatalog(sa, old); err != nil {
		t.Fatal(err)
	}
	saveIdentity(conn, region1, sa.keyHash, sa.Identity)
	ctl := &fakeControl{fmErr: errors.New("throttled")}
	m := managerWith(conn, func(context.Context, Connection) (*Session, error) { return sa, nil }, ctl)
	m.Prime()
	m.Start(context.Background())
	if st := m.Status(); st.Phase != PhaseError || st.Err == nil {
		t.Fatalf("status after failed refresh = %+v", st)
	}
	if !m.Serves("amazon.nova-pro-v1:0") {
		t.Fatal("failed background refresh dropped the last good catalog")
	}
}
