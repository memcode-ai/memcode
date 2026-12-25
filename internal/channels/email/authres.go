package email

import (
	"net"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// Sender authentication: the RFC From address is trivially spoofable, so before a sender is
// matched against the allow-list, the receiving provider's SPF/DKIM verdict must vouch for it.
// The mailbox provider records that verdict in the Authentication-Results header it PREPENDS on
// receipt (RFC 8601) — so only the topmost instance counts; any instance below it could have
// been written by the sender themselves. A provider that adds none would leave a sender's own
// header on top, so the topmost one must also name the mailbox provider (its authserv-id).
// The gate is FAIL CLOSED: no topmost Authentication-Results from the provider, or no aligned
// spf=pass / dkim=pass in it, means the message is
// refused (logged and skipped durably in pollOnce). A mailbox provider that adds no
// Authentication-Results header at all therefore cannot authorize anyone — that is the
// documented trade-off: an unauthenticatable identity must never drive the agent.

// authServ is which authserv-id the mailbox provider writes.
type authServ struct {
	configured string // EMAIL_AUTH_SERVID / auth_serv_id: overrides the derivation
	imapHost   string // host[:port]
}

// knownAuthServ maps a provider's IMAP domain to the domain its verdicts name,
// where the two differ.
var knownAuthServ = map[string]string{
	"gmail.com":      "mx.google.com",
	"googlemail.com": "mx.google.com",
	"fastmail.com":   "messagingengine.com",
	"me.com":         "icloud.com",
}

// matches reports whether id (the header's authserv-id, "" when it has none)
// is the mailbox provider's.
func (a authServ) matches(id string) bool {
	id = strings.TrimSuffix(strings.ToLower(strings.Trim(id, `"`)), ".")
	under := func(domain string) bool { return id == domain || strings.HasSuffix(id, "."+domain) }
	if want := strings.ToLower(strings.TrimSpace(a.configured)); want != "" {
		return id != "" && under(want)
	}
	host := strings.ToLower(a.imapHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if net.ParseIP(host) != nil {
		return false
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return false
	}
	switch domain {
	case "office365.com", "outlook.com":
		// Microsoft writes its verdict without an authserv-id.
		return id == "" || under("outlook.com")
	}
	if known, ok := knownAuthServ[domain]; ok {
		domain = known
	}
	return id != "" && under(domain)
}

// authServID is the first token of a header value, "" when the header starts
// straight at a method=result.
func authServID(header string) string {
	first, _, _ := strings.Cut(header, ";")
	fields := strings.Fields(first)
	if len(fields) == 0 || strings.Contains(fields[0], "=") {
		return ""
	}
	return fields[0]
}

// SetAuthServID names the authserv-id the mailbox provider writes, for servers
// whose verdicts don't carry their IMAP host's domain.
func (c *Channel) SetAuthServID(id string) { c.auth.configured = strings.TrimSpace(id) }

// senderAuthenticated reports whether the provider's topmost Authentication-Results header
// carries an SPF or DKIM pass aligned (relaxed: equal, or subdomain on a dot boundary) with
// the RFC From domain.
func (c *Channel) senderAuthenticated(p parsedMessage) bool {
	domain := domainOf(p.from)
	if domain == "" || len(p.authResults) == 0 {
		return false
	}
	ar := stripComments(strings.ToLower(p.authResults[0]))
	if !c.auth.matches(authServID(ar)) {
		return false
	}
	for _, clause := range strings.Split(ar, ";") {
		fields := strings.Fields(clause)
		if len(fields) == 0 {
			continue
		}
		method, verdict, ok := strings.Cut(fields[0], "=")
		if !ok || strings.TrimSpace(verdict) != "pass" {
			continue
		}
		props := fields[1:]
		switch strings.TrimSpace(method) {
		case "spf":
			if propAligned(props, "smtp.mailfrom", domain) || propAligned(props, "smtp.helo", domain) {
				return true
			}
		case "dkim":
			if propAligned(props, "header.d", domain) || propAligned(props, "header.i", domain) {
				return true
			}
		}
	}
	return false
}

// propAligned reports whether any key=value property names a domain aligned with the From
// domain. Values that are addresses (smtp.mailfrom, header.i) are reduced to their domain.
func propAligned(props []string, key, fromDomain string) bool {
	for _, kv := range props {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if i := strings.LastIndexByte(v, '@'); i >= 0 {
			v = v[i+1:]
		}
		if domainAligned(v, fromDomain) {
			return true
		}
	}
	return false
}

// domainAligned implements relaxed alignment: the authenticated domain and the From domain are
// equal, or one is a subdomain of the other on a dot boundary.
func domainAligned(d, from string) bool {
	d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
	from = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(from)), ".")
	if d == "" || from == "" {
		return false
	}
	return d == from || strings.HasSuffix(from, "."+d) || strings.HasSuffix(d, "."+from)
}

// domainOf returns the domain of an address, "" when there is none.
func domainOf(addr string) string {
	i := strings.LastIndexByte(addr, '@')
	if i < 0 || i == len(addr)-1 {
		return ""
	}
	return addr[i+1:]
}

// stripComments removes RFC 5322 parenthesized comments (possibly nested) so free-text like
// "spf=pass (google.com: domain of a@b designates …)" can't confuse the property scan.
func stripComments(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}
