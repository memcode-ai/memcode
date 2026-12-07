package cloudclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/memcode-ai/memcode/internal/wire"
)

// WebSearchModel proxies /v1/websearch on exactly the bound model, sending
// the binding claim and its payer so the gateway validates and enforces them
// (it never charges credits for a byok_only binding).
func (c *Client) WebSearchModel(ctx context.Context, query string, b wire.ExecutionBinding) (string, error) {
	return c.webText(ctx, "/v1/websearch", sideBody(b, map[string]any{"query": query}))
}

// WebFetchModel proxies /v1/webfetch the same way.
func (c *Client) WebFetchModel(ctx context.Context, url string, b wire.ExecutionBinding) (string, error) {
	return c.webText(ctx, "/v1/webfetch", sideBody(b, map[string]any{"url": url}))
}

func sideBody(b wire.ExecutionBinding, in map[string]any) map[string]any {
	in["model"] = b.Model
	in["memcode_billing"] = b.Billing
	in["memcode_binding"] = map[string]string{
		"context_id": b.ContextID, "model": b.Model, "source": b.Source,
		"billing": b.Billing, "credential": b.Credential,
	}
	return in
}

func (c *Client) webText(ctx context.Context, path string, in map[string]any) (string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	resp, raw, err := c.postWithRetry(ctx, path, body, false, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if raw == nil {
		raw, _ = io.ReadAll(resp.Body)
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(resp.StatusCode, raw)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decoding gateway response: %w", err)
	}
	return out.Text, nil
}
