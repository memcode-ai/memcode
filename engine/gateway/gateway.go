// Package gateway is the model for a program that hosts the engine itself: it
// sends requests to the memcode gateway, which resolves the provider, applies
// the key owner's own provider keys and meters usage.
package gateway

import (
	"context"

	"github.com/memcode-ai/memcode/engine"
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/providers/memcode"
)

// Model is one caller's connection to the gateway. The token is the caller's
// own, so use one Model per principal and never share it between them.
type Model struct{ transport *memcode.Transport }

var (
	_ engine.Model          = (*Model)(nil)
	_ engine.StreamingModel = (*Model)(nil)
)

// New returns a Model that calls the gateway at baseURL with token.
func New(baseURL, token string) *Model {
	return &Model{memcode.New(memcode.Config{BaseURL: baseURL, Token: token})}
}

// Complete sends req and returns the whole reply.
func (m *Model) Complete(ctx context.Context, req wire.Request) (wire.Response, error) {
	return m.transport.Complete(ctx, pinned(req))
}

// Stream sends req, reporting the reply as it arrives.
func (m *Model) Stream(ctx context.Context, req wire.Request, h wire.StreamHandler) (wire.Response, error) {
	return m.transport.Stream(ctx, pinned(req), h)
}

// pinned names the model on the wire from Request.Model when no pin is set.
func pinned(req wire.Request) wire.Request {
	if req.Pin == "" {
		req.Pin = req.Model
	}
	return req
}
