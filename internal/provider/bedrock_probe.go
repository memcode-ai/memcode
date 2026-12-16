package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/wire"
)

// BedrockProbe is the result of an explicit, user-requested inference test.
type BedrockProbe struct {
	Model    string // display name
	ID       string // canonical id
	Route    string
	Target   string
	OK       bool
	Tools    bedrock.Tri // whether the model called the offered tool
	Reply    string
	Usage    wire.Response
	CostUSD  float64
	Priced   bool
	Err      error
	Access   bedrock.Access
	Rejected string // why the probe was not sent (blocking access state)
}

// probeMaxTokens bounds the probe's output. The prompt is ~60 tokens, so a
// probe costs a fraction of a cent on any Bedrock model.
const probeMaxTokens = 256

// BedrockTest runs ONE small inference against model on the connection, offering
// a single tool, to establish (and record) whether the account can actually
// invoke it and whether tool use works. It is only ever run on explicit request
// (/bedrock test, memcode bedrock test) — discovery never probes. The request
// passes the outbound guard under a probe-scoped binding identity.
func BedrockTest(ctx context.Context, mgr *bedrock.Manager, model string) BedrockProbe {
	res, err := mgr.Resolve(ctx, model)
	if err != nil {
		return BedrockProbe{ID: model, Err: err}
	}
	p := BedrockProbe{Model: res.Model.Name, ID: res.Model.ID, Route: res.Choice.Route.String(), Target: res.Choice.Target.InvocationID}
	// An explicit test is the retest path: quotas and metadata are re-read
	// now, so a stale "zero quota" or "agreement required" never blocks it.
	// A restricted state from an earlier inference failure does not stop the
	// test — sending it is the only way to learn AWS has lifted the block.
	p.Access = mgr.RecheckAccess(ctx, res)
	if p.Access.State == bedrock.StateAgreementRequired || p.Access.State == bedrock.StateZeroQuota {
		p.Rejected = "not sent: AWS reports " + p.Access.State.Label() + " for " + res.Choice.Target.InvocationID + " right now (re-read just now; a test would only fail)"
		return p
	}

	probeRes := res
	offerTools := res.Caps.Tools != bedrock.No
	if offerTools {
		probeRes.Caps.Tools = bedrock.Yes // allow the converse adapter to send toolConfig for the test
	}
	ad, err := buildBedrockAdapter(probeRes, mgr.SourceName())
	if err != nil {
		p.Err = err
		return p
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	b := wire.ExecutionBinding{ContextID: hex.EncodeToString(id[:]), Scope: "bedrock-test", Model: res.Model.ID, Provider: bedrock.DynamicVendor,
		Source: mgr.SourceName(), Account: res.Session.Identity.Account, Credential: res.Session.CredentialID(),
		WireModel: res.Choice.Target.InvocationID, Destination: res.Base}
	req := wire.Request{
		Model: res.Choice.Target.InvocationID, Pin: res.Choice.Target.InvocationID, Binding: &b, Purpose: "bedrock-test",
		System:    "You are a connectivity test. Follow the instruction exactly.",
		MaxTokens: probeMaxTokens,
		Messages:  []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("Reply with the single word: ok")}}},
	}
	if offerTools {
		req.Messages[0].Blocks = []wire.Block{wire.TextBlock("Call the `ping` tool once with value \"ok\". Do not reply with text.")}
		req.Tools = []wire.ToolDef{{Name: "ping", Description: "Connectivity check. Call it with value \"ok\".",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []string{"value"}}}}
	}
	resp, err := ad.Stream(outboundCtx(ctx, b, "bedrock-test"), req, wire.StreamHandler{})
	p.Usage = resp
	if err != nil {
		cerr := bedrock.Classify(err, bedrock.ErrContext{Model: res.Model.Name, Region: res.Session.Region, Account: res.Session.Identity.Account,
			Method: res.Session.Method, Profile: res.Session.Conn.Profile, ZeroQuota: mgr.ZeroQuota(res), Route: p.Route})
		var be *bedrock.Error
		if errors.As(cerr, &be) {
			mgr.RecordFailure(res, be)
		}
		p.Err = cerr
		p.Access = mgr.AccessFor(res)
		return p
	}
	p.OK, p.Reply = true, resp.Text()
	v := bedrock.Verified{}
	if offerTools {
		if len(resp.ToolUses()) > 0 {
			v.Tools, p.Tools = bedrock.Yes, bedrock.Yes
		} else {
			// The model answered but did not call the tool: not proof of
			// absence, so it stays unknown rather than "no".
			p.Tools = bedrock.Unknown
		}
	}
	mgr.RecordSuccess(res, v)
	p.Access = mgr.AccessFor(res)
	if card, ok := mgr.Rates(res); ok {
		p.Priced, p.CostUSD = true, card.Cost(resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens, resp.CacheWriteTokens, resp.CacheWrite1hTokens)
	}
	RefreshBedrockModels(mgr)
	return p
}

// String renders a one-line probe summary.
func (p BedrockProbe) String() string {
	if p.Rejected != "" {
		return fmt.Sprintf("%s: %s", p.Model, p.Rejected)
	}
	if !p.OK {
		return fmt.Sprintf("%s via %s (%s): FAILED — %v", p.Model, p.Route, p.Target, p.Err)
	}
	tools := "tool use unverified (model replied without calling the tool)"
	if p.Tools == bedrock.Yes {
		tools = "tool use verified"
	}
	cost := "unpriced"
	if p.Priced {
		cost = fmt.Sprintf("≈$%.5f at AWS list price", p.CostUSD)
	}
	return fmt.Sprintf("%s via %s (%s): verified working · %s · %d in / %d out tokens · %s",
		p.Model, p.Route, p.Target, tools, p.Usage.InputTokens+p.Usage.CacheReadTokens+p.Usage.CacheWriteTokens, p.Usage.OutputTokens, cost)
}
