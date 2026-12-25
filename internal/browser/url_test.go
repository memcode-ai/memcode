package browser

import "testing"

func TestCheckURL(t *testing.T) {
	for _, u := range []string{"http://localhost:3000", "https://example.invalid/a", "HTTPS://EXAMPLE.INVALID", "about:blank", "data:text/html,hi"} {
		if err := CheckURL(u); err != nil {
			t.Errorf("CheckURL(%q) = %v", u, err)
		}
	}
	for _, u := range []string{"file:///etc/hosts", "FILE:///etc/hosts", " file:///etc/hosts", "view-source:file:///etc/hosts", "chrome://settings", "javascript:alert(1)", "filesystem:http://a/temporary/x", "/etc/hosts", "localhost:3000", "\tfi\nle:///etc/hosts", ""} {
		if err := CheckURL(u); err == nil {
			t.Errorf("CheckURL(%q) allowed", u)
		}
	}
}
