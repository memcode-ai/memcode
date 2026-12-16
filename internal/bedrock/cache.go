package bedrock

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// cacheKey partitions caches by account, region and principal: two roles in
// one account can see different application profiles and quotas, and two
// accounts never share anything.
func cacheKey(account, region, principal string) string {
	sum := sha256.Sum256([]byte(principal))
	acct := account
	if acct == "" {
		acct = "unknown"
	}
	return sanitize(acct) + "-" + sanitize(region) + "-" + hex.EncodeToString(sum[:6])
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, s)
}

func cacheDir(s *Session) string {
	return filepath.Join(Dir(), "cache", cacheKey(s.Identity.Account, s.Region, s.CredentialID()))
}

// LoadCatalog returns the last saved catalog for the session's partition;
// (nil, nil) when none exists. A snapshot taken under a different principal
// is never returned.
func LoadCatalog(s *Session) (*Catalog, error) {
	var c Catalog
	err := readJSON(filepath.Join(cacheDir(s), "catalog.json"), &c)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.Version != catalogVersion || c.Principal != s.CredentialID() || c.Region != s.Region {
		return nil, nil
	}
	if err := validateCatalog(&c, s); err != nil {
		return nil, err // the file is left as is; the next good discovery replaces it
	}
	return &c, nil
}

// SaveCatalog replaces the partition's catalog. Callers save only a
// successful discovery, so a failed refresh never destroys the last good one.
func SaveCatalog(s *Session, c *Catalog) error {
	return writeJSON(filepath.Join(cacheDir(s), "catalog.json"), c)
}

// LoadAccess returns the partition's access book (empty when none).
func LoadAccess(s *Session) *AccessBook {
	b := &AccessBook{Version: 1, Account: s.Identity.Account, Region: s.Region, Principal: s.CredentialID(), Models: map[string]Access{}}
	var saved AccessBook
	if readJSON(filepath.Join(cacheDir(s), "access.json"), &saved) == nil && saved.Principal == b.Principal && validateAccess(&saved, s) == nil {
		if saved.Models != nil {
			b.Models = saved.Models
		}
		b.Quotas, b.QuotasAt = saved.Quotas, saved.QuotasAt
	}
	return b
}

// SaveAccess persists the access book.
func SaveAccess(s *Session, b *AccessBook) error {
	return writeJSON(filepath.Join(cacheDir(s), "access.json"), b)
}

// ClearCaches removes every cache partition (used by disconnect when no
// connection references the account any more is not tracked; caches carry no
// secrets, so they are only removed on explicit request).
func ClearCaches() error { return os.RemoveAll(filepath.Join(Dir(), "cache")) }

// IdentityTTL bounds how long a key-keyed identity is reused without STS.
// The key→principal mapping never changes, so this only limits staleness of
// the cache file itself (e.g. a key revoked and the account closed).
const IdentityTTL = 24 * time.Hour

// identityEntry is one connection's last verified identity, keyed by the hash
// of the access key id it was verified for. No credential material.
type identityEntry struct {
	KeyHash  string    `json:"key_hash"`
	Region   string    `json:"region"`
	Identity Identity  `json:"identity"`
	At       time.Time `json:"verified_at"`
}

var identityMu sync.Mutex

func identityPath() string { return filepath.Join(Dir(), "cache", "identity.json") }

func identityKey(conn Connection) string { return conn.Name + "|" + conn.Profile }

func readIdentities() map[string]identityEntry {
	m := map[string]identityEntry{}
	_ = readJSON(identityPath(), &m)
	return m
}

func cachedIdentity(conn Connection, region, kh string) (Identity, bool) {
	if kh == "" {
		return Identity{}, false
	}
	identityMu.Lock()
	defer identityMu.Unlock()
	e, ok := readIdentities()[identityKey(conn)]
	if ok && validateIdentityEntry(e) != nil {
		ok = false
	}
	if !ok || e.KeyHash != kh || e.Region != region || e.Identity.Account == "" || time.Since(e.At) > IdentityTTL {
		return Identity{}, false
	}
	return e.Identity, true
}

func saveIdentity(conn Connection, region, kh string, id Identity) {
	if kh == "" || id.Account == "" {
		return
	}
	identityMu.Lock()
	defer identityMu.Unlock()
	m := readIdentities()
	m[identityKey(conn)] = identityEntry{KeyHash: kh, Region: region, Identity: id, At: time.Now().UTC()}
	_ = writeJSON(identityPath(), m)
}

// LastIdentity returns the connection's last verified identity and region
// without any network or credential access — used only to show the cached
// catalog at start-up before sign-in completes. Never used for binding.
func LastIdentity(conn Connection) (Identity, string, bool) {
	identityMu.Lock()
	defer identityMu.Unlock()
	e, ok := readIdentities()[identityKey(conn)]
	if ok && validateIdentityEntry(e) != nil {
		ok = false
	}
	if !ok || e.Identity.Account == "" {
		return Identity{}, "", false
	}
	return e.Identity, e.Region, true
}

// forgetIdentity drops a connection's cached identity (disconnect).
func forgetIdentity(conn Connection) {
	identityMu.Lock()
	defer identityMu.Unlock()
	m := readIdentities()
	if _, ok := m[identityKey(conn)]; ok {
		delete(m, identityKey(conn))
		_ = writeJSON(identityPath(), m)
	}
}
