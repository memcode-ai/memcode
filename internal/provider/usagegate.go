package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/atomicfile"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

// usagegate.go — the shared record of credentials that are at a provider
// usage limit. When one agent learns that a credential is exhausted until T,
// every other agent bound to the same credential (sub-agents, explore
// scouts, other memcode processes, daemon jobs) is refused locally until T
// instead of each one hammering the provider to rediscover the limit. The
// refusal is an ErrQuotaExhausted with FromGate set, which the runtime waits
// out exactly like a provider-reported limit. The gate never chooses another
// credential or model: it only says "not before T".

type gateEntry struct {
	ResetAt time.Time           `json:"reset_at"`
	Class   provcore.ErrorClass `json:"class"`
	Window  string              `json:"window,omitempty"`
	Credits string              `json:"credits,omitempty"`
	Status  int                 `json:"status,omitempty"`
	Source  SourceInfo          `json:"source"`
}

type usageGate struct {
	mu sync.Mutex
	m  map[string]gateEntry
}

var gate = &usageGate{m: map[string]gateEntry{}}

// UsageGateDir is where gate entries persist across processes. "" = the
// user-global default (disabled under `go test` unless a test sets it).
var UsageGateDir = ""

func gateDir() string {
	if UsageGateDir != "" {
		return UsageGateDir
	}
	if testing.Testing() {
		return ""
	}
	return filepath.Join(statedir.Home(), "usage-limits")
}

func gateFile(key string) string {
	dir := gateDir()
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json")
}

// gateKey identifies the exhausted credential: the binding's source,
// configured credential and account. A model-scoped window (Anthropic's
// weekly Opus window) adds the model, so it never blocks another model on
// the same credential.
func gateKey(b *wire.ExecutionBinding, model string, modelScoped bool) string {
	if b == nil {
		return ""
	}
	k := strings.Join([]string{b.Source, b.Credential, b.Account}, "|")
	if modelScoped {
		k += "|" + model
	}
	return k
}

// hold returns the active limit for a binding, if any, without calling the
// provider. It checks the credential-wide key and the model-scoped key.
func (g *usageGate) hold(b *wire.ExecutionBinding) (*ErrQuotaExhausted, bool) {
	if b == nil {
		return nil, false
	}
	now := timeNow()
	for _, key := range []string{gateKey(b, b.Model, false), gateKey(b, b.Model, true)} {
		e, ok := g.lookup(key, now)
		if !ok {
			continue
		}
		return &ErrQuotaExhausted{
			Source: e.Source, Status: e.Status, ResetAt: e.ResetAt, Class: e.Class,
			Window: e.Window, Credits: e.Credits, Key: key, FromGate: true,
		}, true
	}
	return nil, false
}

func (g *usageGate) lookup(key string, now time.Time) (gateEntry, bool) {
	g.mu.Lock()
	e, ok := g.m[key]
	g.mu.Unlock()
	if !ok {
		if p := gateFile(key); p != "" {
			if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &e) == nil {
				ok = true
			}
		}
	}
	if !ok {
		return gateEntry{}, false
	}
	if !e.ResetAt.After(now) {
		g.clear(key)
		return gateEntry{}, false
	}
	return e, true
}

// record publishes a limit with a known reset time. A limit without one is
// never recorded: nothing can say when it ends.
func (g *usageGate) record(exh *ErrQuotaExhausted) {
	if exh == nil || exh.Key == "" || exh.ResetAt.IsZero() || exh.FromGate {
		return
	}
	e := gateEntry{ResetAt: exh.ResetAt, Class: exh.Class, Window: exh.Window, Credits: exh.Credits, Status: exh.Status, Source: exh.Source}
	g.mu.Lock()
	g.m[exh.Key] = e
	g.mu.Unlock()
	if p := gateFile(exh.Key); p != "" {
		if b, err := json.Marshal(e); err == nil && os.MkdirAll(filepath.Dir(p), 0o700) == nil {
			_ = atomicfile.WriteFile(p, b, 0o600)
		}
	}
}

func (g *usageGate) clear(key string) {
	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	if p := gateFile(key); p != "" {
		_ = os.Remove(p)
	}
}

// ResetUsageGate drops every in-process gate entry (tests).
func ResetUsageGate() {
	gate.mu.Lock()
	gate.m = map[string]gateEntry{}
	gate.mu.Unlock()
}
