// Package gateway is the model for a program that hosts the engine itself: it
// sends requests to the memcode gateway, which resolves the provider, applies
// the key owner's own provider keys and meters usage.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"

	"github.com/memcode-ai/memcode/engine"
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/providers/memcode"
)

// Payer is who pays for a request. The caller states it: the gateway never
// chooses, and a request for the user's own key never spends credits.
type Payer string

const (
	// Credits spends memcode credits.
	Credits Payer = "credits"
	// OwnKey uses the user's own key for the model's vendor, and nothing else.
	OwnKey Payer = "byok_only"
)

// Model is one caller's connection to the gateway. The token is the caller's
// own, so use one Model per principal and never share it between them.
type Model struct {
	transport *memcode.Transport
	payer     Payer
	context   string
	identity  string
}

var (
	_ engine.Model          = (*Model)(nil)
	_ engine.StreamingModel = (*Model)(nil)
)

// New returns a Model that calls the gateway at baseURL with token, billed to
// payer.
func New(baseURL, token string, payer Payer) *Model {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	sum := sha256.Sum256([]byte(token))
	return &Model{
		transport: memcode.New(memcode.Config{BaseURL: baseURL, Token: token}),
		payer:     payer,
		context:   hex.EncodeToString(id),
		// The gateway refuses a binding made for another key.
		identity: "key:" + hex.EncodeToString(sum[:8]),
	}
}

// Complete sends req and returns the whole reply.
func (m *Model) Complete(ctx context.Context, req wire.Request) (wire.Response, error) {
	return m.transport.Complete(ctx, m.bound(req))
}

// Stream sends req, reporting the reply as it arrives.
func (m *Model) Stream(ctx context.Context, req wire.Request, h wire.StreamHandler) (wire.Response, error) {
	return m.transport.Stream(ctx, m.bound(req), h)
}

// bound names the model on the wire (from Request.Model when no pin is set) and
// binds the request to that model, this key and its payer.
func (m *Model) bound(req wire.Request) wire.Request {
	if req.Pin == "" {
		req.Pin = req.Model
	}
	req.Binding = &wire.ExecutionBinding{
		ContextID: m.context, Model: req.Pin, Source: "gateway",
		Billing: string(m.payer), Credential: m.identity,
	}
	return req
}
