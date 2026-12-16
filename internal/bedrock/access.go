package bedrock

import (
	"context"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	sq "github.com/aws/aws-sdk-go-v2/service/servicequotas"
)

// AccessState is what is known about whether THIS account can actually run
// a model. Discovery alone never yields more than Discovered: AWS can list a
// model, report its agreement AVAILABLE and authorization AUTHORIZED, and
// still refuse inference (zero applied quota, identity verification, an
// account-level restriction). Only a successful inference proves access.
type AccessState string

const (
	StateDiscovered        AccessState = "discovered"         // listed; no access metadata checked yet
	StateAgreementRequired AccessState = "agreement-required" // a commercial agreement / model access request is needed
	StateRestricted        AccessState = "access-restricted"  // authorization, entitlement or region refused, or inference was denied
	StateZeroQuota         AccessState = "zero-quota"         // applied inference quota is 0 for the route memcode would use
	StateUnverified        AccessState = "available-unverified"
	StateVerified          AccessState = "verified" // a real inference on this account succeeded
)

// Label is the user-facing wording.
func (s AccessState) Label() string {
	switch s {
	case StateAgreementRequired:
		return "agreement required"
	case StateRestricted:
		return "access restricted"
	case StateZeroQuota:
		return "zero quota"
	case StateUnverified:
		return "available, unverified"
	case StateVerified:
		return "verified working"
	}
	return "discovered"
}

// Blocking reports whether the state means inference will not work until the
// user acts (as opposed to "not yet proven").
func (s AccessState) Blocking() bool {
	return s == StateAgreementRequired || s == StateRestricted || s == StateZeroQuota
}

// Verified records capabilities a live test established on this account.
type Verified struct {
	Tools         Tri       `json:"tools,omitempty"`
	ParallelTools Tri       `json:"parallel_tools,omitempty"`
	CachePoints   Tri       `json:"cache_points,omitempty"`
	At            time.Time `json:"at,omitempty"`
	Target        string    `json:"target,omitempty"`
	Route         string    `json:"route,omitempty"`
}

// Access is one model's access record.
type Access struct {
	State         AccessState        `json:"state"`
	Detail        string             `json:"detail,omitempty"`
	CheckedAt     time.Time          `json:"checked_at,omitempty"`
	Agreement     string             `json:"agreement,omitempty"`
	Authorization string             `json:"authorization,omitempty"`
	Entitlement   string             `json:"entitlement,omitempty"`
	RegionAvail   string             `json:"region_availability,omitempty"`
	Quotas        map[string]float64 `json:"quotas,omitempty"` // route scope → applied tokens/requests-per-minute floor
	Verified      Verified           `json:"verified,omitempty"`
	LastError     string             `json:"last_error,omitempty"`
	LastErrorAt   time.Time          `json:"last_error_at,omitempty"`
	RequestID     string             `json:"request_id,omitempty"`
	// ErrorTarget and ErrorState scope an inference failure to the exact
	// invocation target it happened on: a zero quota or a denial on one
	// profile or endpoint never blocks a different target.
	ErrorTarget string      `json:"error_target,omitempty"`
	ErrorState  AccessState `json:"error_state,omitempty"`
	// Target is the invocation target State was last derived for.
	Target string `json:"target,omitempty"`
}

// errorStands reports whether the last inference failure was a blocking one
// on target and has not since been superseded by a success on that target.
func (a Access) errorStands(target string) bool {
	return !a.LastErrorAt.IsZero() && a.ErrorTarget == target && a.ErrorState.Blocking() &&
		!(a.Verified.Target == target && a.Verified.At.After(a.LastErrorAt))
}

// For derives the access state for one exact target from the stored record
// and the book's applied quotas. Pure: no network, no mutation. Metadata
// (agreement, authorization, entitlement, region) is per model; quotas,
// verification and inference failures are per target.
func (b *AccessBook) For(m Model, rc RouteChoice) Access {
	a := b.Models[m.ID]
	a.Quotas = b.QuotasFor(m)
	a.State = deriveState(a, scopeOf(rc), rc.Target.InvocationID)
	a.Target = rc.Target.InvocationID
	return a
}

// AccessBook is the per-(account, region, principal) access store, cached
// independently of the model catalog.
type AccessBook struct {
	Version   int               `json:"version"`
	Account   string            `json:"account"`
	Region    string            `json:"region"`
	Principal string            `json:"principal"`
	Models    map[string]Access `json:"models"`
	QuotasAt  time.Time         `json:"quotas_at,omitempty"`
	Quotas    []Quota           `json:"quotas,omitempty"`
}

// Quota is one applied Bedrock service quota relevant to inference.
type Quota struct {
	Name  string  `json:"name"`
	Code  string  `json:"code"`
	Value float64 `json:"value"`
}

// MetadataAPI is what the lightweight (non-inference) access check calls.
type MetadataAPI interface {
	GetFoundationModelAvailability(ctx context.Context, in *bedrock.GetFoundationModelAvailabilityInput, optFns ...func(*bedrock.Options)) (*bedrock.GetFoundationModelAvailabilityOutput, error)
}

// QuotaAPI lists applied service quotas.
type QuotaAPI interface {
	ListServiceQuotas(ctx context.Context, in *sq.ListServiceQuotasInput, optFns ...func(*sq.Options)) (*sq.ListServiceQuotasOutput, error)
}

// RefreshQuotas reloads the applied inference quotas (one paginated listing,
// no inference). Kept on failure: an error leaves the previous list intact.
func (b *AccessBook) RefreshQuotas(ctx context.Context, q QuotaAPI) error {
	var out []Quota
	var next *string
	for {
		pg, err := q.ListServiceQuotas(ctx, &sq.ListServiceQuotasInput{ServiceCode: aws.String("bedrock"), NextToken: next, MaxResults: aws.Int32(100)})
		if err != nil {
			return err
		}
		for _, x := range pg.Quotas {
			name := aws.ToString(x.QuotaName)
			l := strings.ToLower(name)
			if !strings.Contains(l, "per minute") || x.Value == nil {
				continue
			}
			out = append(out, Quota{Name: name, Code: aws.ToString(x.QuotaCode), Value: *x.Value})
		}
		if pg.NextToken == nil {
			break
		}
		next = pg.NextToken
	}
	b.Quotas, b.QuotasAt = out, time.Now().UTC()
	return nil
}

// quotaScope classifies a quota name by the route it governs.
func quotaScope(name string) string {
	l := strings.ToLower(name)
	switch {
	case strings.HasPrefix(l, "[bedrock-mantle endpoint]"):
		return "mantle"
	case strings.HasPrefix(l, "global cross-region"):
		return "global"
	case strings.HasPrefix(l, "cross-region"):
		return "geo"
	case strings.HasPrefix(l, "on-demand"):
		return "region"
	}
	return ""
}

// QuotasFor returns the lowest applied per-minute quota per route scope that
// names this model ("for <Provider> <Name>" or "for <Name>"). Matching is by
// AWS's own model display name; an unmatched model has unknown quotas.
func (b *AccessBook) QuotasFor(m Model) map[string]float64 {
	full := strings.ToLower(strings.TrimSpace(m.Provider + " " + m.Name))
	short := strings.ToLower(strings.TrimSpace(m.Name))
	out := map[string]float64{}
	for _, q := range b.Quotas {
		i := strings.LastIndex(strings.ToLower(q.Name), " for ")
		if i < 0 {
			continue
		}
		subject := strings.ToLower(strings.TrimSpace(q.Name[i+5:]))
		if subject != full && subject != short {
			continue
		}
		scope := quotaScope(q.Name)
		if scope == "" {
			continue
		}
		if v, ok := out[scope]; !ok || q.Value < v {
			out[scope] = q.Value
		}
	}
	return out
}

// scopeOf maps a route choice onto the quota scope that governs it.
func scopeOf(rc RouteChoice) string {
	if rc.Target.Endpoint == EndpointMantle {
		return "mantle"
	}
	switch rc.Target.Routing() {
	case RoutingGlobal:
		return "global"
	case RoutingGeo:
		return "geo"
	case RoutingInRegion:
		return "region"
	}
	return ""
}

// MetaResult is one model-availability lookup (no state).
type MetaResult struct {
	Agreement, AgreementMsg, Authorization, Entitlement, Region string
	Err                                                         error
	Skipped                                                     bool // the route has no availability API (mantle)
}

// FetchMeta calls GetFoundationModelAvailability for a model on a runtime
// route. Free, read-only, no inference. Safe to run concurrently.
func FetchMeta(ctx context.Context, meta MetadataAPI, m Model, rc RouteChoice) MetaResult {
	if meta == nil || rc.Target.Endpoint != EndpointRuntime {
		return MetaResult{Skipped: true}
	}
	out, err := meta.GetFoundationModelAvailability(ctx, &bedrock.GetFoundationModelAvailabilityInput{ModelId: aws.String(m.BaseID)})
	if err != nil {
		return MetaResult{Err: err}
	}
	r := MetaResult{Authorization: string(out.AuthorizationStatus), Entitlement: string(out.EntitlementAvailability), Region: string(out.RegionAvailability)}
	if out.AgreementAvailability != nil {
		r.Agreement = string(out.AgreementAvailability.Status)
		r.AgreementMsg = aws.ToString(out.AgreementAvailability.ErrorMessage)
	}
	return r
}

// Apply records a metadata result plus the stored quotas and derives the
// model's state. It performs NO inference, so a clean result is
// StateUnverified, never StateVerified; a prior successful inference keeps
// StateVerified unless the metadata now shows a blocking condition.
func (b *AccessBook) Apply(m Model, rc RouteChoice, r MetaResult) Access {
	a := b.Models[m.ID]
	a.CheckedAt = time.Now().UTC()
	a.Detail = ""
	switch {
	case r.Err != nil:
		a.Detail = "availability check failed: " + r.Err.Error()
	case !r.Skipped:
		a.Agreement, a.Authorization, a.Entitlement, a.RegionAvail = r.Agreement, r.Authorization, r.Entitlement, r.Region
		a.Detail = r.AgreementMsg
	}
	a.Quotas = b.QuotasFor(m)
	a.State = deriveState(a, scopeOf(rc), rc.Target.InvocationID)
	a.Target = rc.Target.InvocationID
	if b.Models == nil {
		b.Models = map[string]Access{}
	}
	b.Models[m.ID] = a
	return a
}

// Check is FetchMeta + Apply (single-threaded callers and tests).
func (b *AccessBook) Check(ctx context.Context, meta MetadataAPI, m Model, rc RouteChoice) Access {
	return b.Apply(m, rc, FetchMeta(ctx, meta, m, rc))
}

// deriveState is the state of one exact target. Order matters: metadata that
// says inference cannot work wins; then the applied quota for THIS target's
// scope; then an inference failure on THIS target; then a success on THIS
// target. Nothing observed on another target or endpoint is applied here.
func deriveState(a Access, scope, target string) AccessState {
	switch {
	case a.Agreement == "NOT_AVAILABLE" || a.Agreement == "ERROR" || a.Agreement == "PENDING":
		return StateAgreementRequired
	case a.Authorization == "NOT_AUTHORIZED", a.Entitlement == "NOT_AVAILABLE", a.RegionAvail == "NOT_AVAILABLE":
		return StateRestricted
	}
	if v, ok := a.Quotas[scope]; ok && v == 0 && scope != "" {
		return StateZeroQuota
	}
	if a.errorStands(target) {
		return a.ErrorState // a blocking inference failure stands until a success on the same target
	}
	if a.Verified.Target == target && !a.Verified.At.IsZero() && a.LastErrorAt.Before(a.Verified.At) {
		return StateVerified
	}
	if a.Agreement == "" && a.Authorization == "" && len(a.Quotas) == 0 {
		return StateDiscovered
	}
	return StateUnverified
}

// RecordSuccess marks a model verified by a real inference on route rc.
func (b *AccessBook) RecordSuccess(id string, rc RouteChoice, v Verified) {
	if b.Models == nil {
		b.Models = map[string]Access{}
	}
	a := b.Models[id]
	v.At, v.Target, v.Route = time.Now().UTC(), rc.Target.InvocationID, rc.Route.String()
	if v.Tools == Unknown {
		v.Tools = a.Verified.Tools
	}
	if v.ParallelTools == Unknown {
		v.ParallelTools = a.Verified.ParallelTools
	}
	if v.CachePoints == Unknown {
		v.CachePoints = a.Verified.CachePoints
	}
	a.Verified, a.State, a.Target = v, StateVerified, rc.Target.InvocationID
	b.Models[id] = a
}

// RecordFailure stores an inference failure on target rc with its classified
// state. A transient failure (rate limit, capacity) is recorded for display
// but never changes the state.
func (b *AccessBook) RecordFailure(id string, rc RouteChoice, e *Error) {
	if b.Models == nil {
		b.Models = map[string]Access{}
	}
	a := b.Models[id]
	a.LastError, a.LastErrorAt, a.RequestID = e.Error(), time.Now().UTC(), e.RequestID
	a.ErrorTarget, a.ErrorState = rc.Target.InvocationID, e.Class.State()
	if a.ErrorState != "" {
		a.State, a.Target = a.ErrorState, rc.Target.InvocationID
	}
	b.Models[id] = a
}
