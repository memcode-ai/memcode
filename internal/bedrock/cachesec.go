package bedrock

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/memcode-ai/memcode/internal/atomicfile"
)

// Cache files are UNTRUSTED INPUT. They are shared state on disk (readable by
// backup/sync tools, left behind by older builds, editable by anyone with the
// user's uid), so a cache entry may speed a start-up and show last-known
// state but never decides who pays or where a credential goes:
//
//   - the execution binding, signing host and credential are always derived
//     from the live session (Resolve, Choose, RuntimeBase), never read from a cache;
//   - every loaded structure is schema-checked (identifiers, region, account
//     ownership, ARNs, endpoint kinds, sizes) and discarded as a whole if any
//     field is off, leaving the on-disk file for the next good write;
//   - files must be regular, not group/world accessible, and size-bounded;
//   - each file carries an HMAC under a per-install key (0600) so partial
//     writes, other-user edits, sync tools and bit rot are detected. A process
//     running as the same user can read that key; that attacker can equally
//     replace memcode or ~/.aws, so it is outside what a cache MAC can defend
//     — schema validation plus live derivation is what bounds the damage.

// MaxCacheFile bounds a local cache file; MaxPublicOffer bounds one public
// price-list response (the real offers are ~1.5 MB).
const (
	MaxCacheFile = 32 << 20
	MaxIndexJSON = 16 << 20
)

// ErrCacheInvalid marks a cache file that failed a size, permission,
// integrity or schema check. Callers treat it as "no cache".
var ErrCacheInvalid = errors.New("bedrock: cache file failed validation")

type macEnvelope struct {
	MAC  string          `json:"mac"`
	Data json.RawMessage `json:"data"`
}

var (
	macKeyOnce sync.Mutex
	macKeys    = map[string][]byte{}
)

func macKeyPath() string { return filepath.Join(Dir(), "cache", ".mac-key") }

func macKey(create bool) ([]byte, error) {
	p := macKeyPath()
	macKeyOnce.Lock()
	defer macKeyOnce.Unlock()
	if k, ok := macKeys[p]; ok {
		return k, nil
	}
	if b, err := readSmall(p, 256); err == nil && len(b) == 32 {
		macKeys[p] = b
		return b, nil
	}
	if !create {
		return nil, ErrCacheInvalid
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	if err := atomicfile.WriteFile(p, k, 0o600); err != nil {
		return nil, err
	}
	macKeys[p] = k
	return k, nil
}

func sign(key, data []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// readSmall reads a regular, private, size-bounded file.
func readSmall(path string, max int64) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrCacheInvalid, filepath.Base(path))
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s is accessible to other users", ErrCacheInvalid, filepath.Base(path))
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrCacheInvalid, filepath.Base(path), fi.Size(), max)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: %s grew past %d bytes", ErrCacheInvalid, filepath.Base(path), max)
	}
	return b, nil
}

// readJSON loads and integrity-checks a cache file into v.
func readJSON(path string, v any) error {
	data, err := readSmall(path, MaxCacheFile)
	if err != nil {
		return err
	}
	var env macEnvelope
	if json.Unmarshal(data, &env) != nil || env.MAC == "" || len(env.Data) == 0 {
		return fmt.Errorf("%w: %s has no integrity record", ErrCacheInvalid, filepath.Base(path))
	}
	key, err := macKey(false)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(sign(key, env.Data)), []byte(env.MAC)) {
		return fmt.Errorf("%w: %s failed its integrity check", ErrCacheInvalid, filepath.Base(path))
	}
	return json.Unmarshal(env.Data, v)
}

// writeJSON writes v with its integrity record, atomically, 0600 in a 0700 dir.
func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	key, err := macKey(true)
	if err != nil {
		return err
	}
	out, err := json.Marshal(macEnvelope{MAC: sign(key, data), Data: data})
	if err != nil {
		return err
	}
	if int64(len(out)) > MaxCacheFile {
		return fmt.Errorf("refusing to write a %d-byte cache file", len(out))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(path, out, 0o600)
}

var (
	idRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+\-]{0,255}$`)
	accountRE = regexp.MustCompile(`^[0-9]{12}$`)
	arnRE     = regexp.MustCompile(`^arn:aws[a-z\-]*:bedrock:([a-z0-9\-]*):([0-9]{0,12}):[A-Za-z0-9._:/+\-]{1,300}$`)
)

func validAccount(a string) bool { return a == "" || accountRE.MatchString(a) }

func shortText(s string, max int) bool { return len(s) <= max && !strings.ContainsAny(s, "\x00\r") }

// validateCatalog rejects a catalog that does not belong to this session or
// carries malformed identifiers, foreign-account/-region ARNs or oversized
// fields. Nothing in a catalog can name a host: endpoints are an enum.
func validateCatalog(c *Catalog, s *Session) error {
	bad := func(f string, a ...any) error {
		return fmt.Errorf("%w: catalog %s", ErrCacheInvalid, fmt.Sprintf(f, a...))
	}
	if c.Account != s.Identity.Account {
		return bad("account %q is not this connection's account", c.Account)
	}
	if !ValidRegion(c.Region) || c.Region != s.Region {
		return bad("region %q", c.Region)
	}
	if len(c.Models) > 4000 || len(c.Warnings) > 100 {
		return bad("too large (%d models, %d warnings)", len(c.Models), len(c.Warnings))
	}
	for _, w := range c.Warnings {
		if !shortText(w, 2000) {
			return bad("warning too long")
		}
	}
	for _, m := range c.Models {
		for _, id := range []string{m.ID, m.BaseID} {
			if !idRE.MatchString(id) {
				return bad("model id %q", id)
			}
		}
		if m.CatalogID != "" && !idRE.MatchString(m.CatalogID) {
			return bad("catalog id %q", m.CatalogID)
		}
		if !shortText(m.Name, 300) || !shortText(m.Provider, 100) || len(m.Targets) > 100 || len(m.Inputs) > 20 {
			return bad("model %q has oversized fields", m.ID)
		}
		for _, t := range m.Targets {
			if err := validTarget(t, c.Account, c.Region); err != nil {
				return bad("model %q: %v", m.ID, err)
			}
		}
	}
	return nil
}

func validTarget(t Target, account, region string) error {
	switch t.Endpoint {
	case EndpointRuntime, EndpointMantle:
	default:
		return fmt.Errorf("endpoint %q", t.Endpoint)
	}
	switch t.Kind {
	case KindFoundation, KindSystem, KindApplication, KindMantle:
	default:
		return fmt.Errorf("target kind %q", t.Kind)
	}
	if !idRE.MatchString(t.InvocationID) && !strings.HasPrefix(t.InvocationID, "arn:") {
		return fmt.Errorf("invocation id %q", t.InvocationID)
	}
	if !shortText(t.Scope, 40) || !shortText(t.Name, 300) {
		return fmt.Errorf("target text too long")
	}
	for _, a := range []string{t.ARN, t.InvocationID} {
		if !strings.HasPrefix(a, "arn:") {
			continue
		}
		m := arnRE.FindStringSubmatch(a)
		if m == nil {
			return fmt.Errorf("malformed ARN %q", a)
		}
		// An ARN names a resource in this account (application profiles) or no
		// account at all (AWS-owned foundation models and system profiles).
		if m[2] != "" && m[2] != account {
			return fmt.Errorf("ARN %q belongs to another account", a)
		}
		if m[1] != "" && t.Kind != KindSystem && m[1] != region {
			return fmt.Errorf("ARN %q is in another region", a)
		}
	}
	return nil
}

func validateAccess(b *AccessBook, s *Session) error {
	bad := func(f string, a ...any) error {
		return fmt.Errorf("%w: access %s", ErrCacheInvalid, fmt.Sprintf(f, a...))
	}
	if b.Account != s.Identity.Account || b.Region != s.Region || b.Principal != s.CredentialID() {
		return bad("belongs to another account, region or principal")
	}
	if len(b.Models) > 4000 || len(b.Quotas) > 5000 {
		return bad("too large")
	}
	for id, a := range b.Models {
		if !idRE.MatchString(id) || !shortText(a.Detail, 2000) || !shortText(a.LastError, 2000) {
			return bad("entry %q", id)
		}
	}
	for _, q := range b.Quotas {
		if math.IsNaN(q.Value) || math.IsInf(q.Value, 0) || q.Value < 0 {
			return bad("quota value")
		}
	}
	return nil
}

func validateIdentityEntry(e identityEntry) error {
	if !accountRE.MatchString(e.Identity.Account) || !ValidRegion(e.Region) || !shortText(e.Identity.ARN, 2048) || !shortText(e.Identity.UserID, 256) {
		return ErrCacheInvalid
	}
	if !strings.HasPrefix(e.Identity.ARN, "arn:") || !strings.Contains(e.Identity.ARN, ":"+e.Identity.Account+":") {
		return ErrCacheInvalid
	}
	return nil
}

func validatePrices(b *PriceBook, region string) error {
	if b.Region != region || len(b.Cards) > 20000 {
		return ErrCacheInvalid
	}
	for _, c := range b.Cards {
		for _, v := range []float64{c.Input, c.Output, c.CacheRead, c.CacheWrite, c.CacheWrite1h} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1e6 {
				return ErrCacheInvalid
			}
		}
	}
	return nil
}
