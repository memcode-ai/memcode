package bedrock

// Offline fakes shared by the bedrock package tests: no network, no AWS
// credentials. Every AWS client the package talks to is an interface (or a
// Manager seam), so these stand in for the control plane, the availability
// metadata API, Service Quotas and the Price List.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	sq "github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"

	"github.com/memcode-ai/memcode/internal/statedir"
)

// isolate points every persisted path (connections, caches, price books) at
// a fresh temp dir and clears the environment knobs this package reads.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv(statedir.EnvHome, home)
	for _, k := range []string{EnvUseBedrock, EnvRouting, "AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", EnvBearerToken} {
		t.Setenv(k, "")
	}
	return home
}

const (
	acctA   = "111111111111"
	acctB   = "222222222222"
	region1 = "us-east-1"
)

func testSession(account, region string) *Session {
	return &Session{
		Conn:     Connection{Name: "test", Region: region},
		Config:   aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider("AKIDTEST", "SECRETTEST", "")},
		Method:   AuthStaticKeys,
		Region:   region,
		Identity: Identity{Account: account, ARN: "arn:aws:iam::" + account + ":user/tester"},
	}
}

func fmArn(region, id string) string { return "arn:aws:bedrock:" + region + "::foundation-model/" + id }

// fm builds a FoundationModelSummary.
func fm(id, provider, name string, in, out []btypes.ModelModality, streaming bool, types ...btypes.InferenceType) btypes.FoundationModelSummary {
	return btypes.FoundationModelSummary{
		ModelId: aws.String(id), ModelArn: aws.String(fmArn(region1, id)), ModelName: aws.String(name), ProviderName: aws.String(provider),
		InputModalities: in, OutputModalities: out, ResponseStreamingSupported: aws.Bool(streaming),
		InferenceTypesSupported: types,
		ModelLifecycle:          &btypes.FoundationModelLifecycle{Status: btypes.FoundationModelLifecycleStatusActive},
	}
}

var (
	textIn    = []btypes.ModelModality{btypes.ModelModalityText}
	textImgIn = []btypes.ModelModality{btypes.ModelModalityText, btypes.ModelModalityImage}
	textOut   = []btypes.ModelModality{btypes.ModelModalityText}
	onDemand  = btypes.InferenceTypeOnDemand
	viaProf   = btypes.InferenceType("INFERENCE_PROFILE")
	provOnly  = btypes.InferenceTypeProvisioned
)

// profile builds an InferenceProfileSummary over the given foundation model
// ARNs (one per routed region).
func profile(id, name string, typ btypes.InferenceProfileType, status btypes.InferenceProfileStatus, modelArns ...string) btypes.InferenceProfileSummary {
	arn := "arn:aws:bedrock:" + region1 + ":" + acctA + ":inference-profile/" + id
	if typ == btypes.InferenceProfileTypeApplication {
		arn = "arn:aws:bedrock:" + region1 + ":" + acctA + ":application-inference-profile/" + id
	}
	p := btypes.InferenceProfileSummary{InferenceProfileId: aws.String(id), InferenceProfileName: aws.String(name),
		InferenceProfileArn: aws.String(arn), Status: status, Type: typ}
	for _, a := range modelArns {
		p.Models = append(p.Models, btypes.InferenceProfileModel{ModelArn: aws.String(a)})
	}
	return p
}

// fakeControl is a ControlAPI over fixed lists. System-defined profiles are
// served in pages of pageSize (0 = one page) to exercise pagination.
type fakeControl struct {
	mu         sync.Mutex
	models     []btypes.FoundationModelSummary
	system     []btypes.InferenceProfileSummary
	app        []btypes.InferenceProfileSummary
	pageSize   int
	fmErr      error
	profileErr error
	calls      int
	maxResults []int32 // MaxResults of every ListInferenceProfiles call
}

func (f *fakeControl) ListFoundationModels(ctx context.Context, in *bedrock.ListFoundationModelsInput, _ ...func(*bedrock.Options)) (*bedrock.ListFoundationModelsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fmErr != nil {
		return nil, f.fmErr
	}
	return &bedrock.ListFoundationModelsOutput{ModelSummaries: f.models}, nil
}

func (f *fakeControl) ListInferenceProfiles(ctx context.Context, in *bedrock.ListInferenceProfilesInput, _ ...func(*bedrock.Options)) (*bedrock.ListInferenceProfilesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.maxResults = append(f.maxResults, aws.ToInt32(in.MaxResults))
	if f.profileErr != nil {
		return nil, f.profileErr
	}
	all := f.system
	if in.TypeEquals == btypes.InferenceProfileTypeApplication {
		all = f.app
	}
	start := 0
	if in.NextToken != nil {
		for i := range all {
			if aws.ToString(all[i].InferenceProfileId) == *in.NextToken {
				start = i
			}
		}
	}
	end := len(all)
	if f.pageSize > 0 && start+f.pageSize < end {
		end = start + f.pageSize
	}
	out := &bedrock.ListInferenceProfilesOutput{InferenceProfileSummaries: all[start:end]}
	if end < len(all) {
		out.NextToken = all[end].InferenceProfileId
	}
	return out, nil
}

// fakeMeta returns a fixed availability answer.
type fakeMeta struct {
	out   *bedrock.GetFoundationModelAvailabilityOutput
	err   error
	calls int
}

func (f *fakeMeta) GetFoundationModelAvailability(ctx context.Context, in *bedrock.GetFoundationModelAvailabilityInput, _ ...func(*bedrock.Options)) (*bedrock.GetFoundationModelAvailabilityOutput, error) {
	f.calls++
	return f.out, f.err
}

func availability(agreement btypes.AgreementStatus, auth btypes.AuthorizationStatus) *bedrock.GetFoundationModelAvailabilityOutput {
	return &bedrock.GetFoundationModelAvailabilityOutput{
		AgreementAvailability:   &btypes.AgreementAvailability{Status: agreement},
		AuthorizationStatus:     auth,
		EntitlementAvailability: btypes.EntitlementAvailabilityAvailable,
		RegionAvailability:      btypes.RegionAvailabilityAvailable,
	}
}

// fakeQuotas serves applied quotas.
type fakeQuotas struct {
	quotas []sqtypes.ServiceQuota
	err    error
}

func (f *fakeQuotas) ListServiceQuotas(ctx context.Context, in *sq.ListServiceQuotasInput, _ ...func(*sq.Options)) (*sq.ListServiceQuotasOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &sq.ListServiceQuotasOutput{Quotas: f.quotas}, nil
}

func quota(name, code string, v float64) sqtypes.ServiceQuota {
	return sqtypes.ServiceQuota{QuotaName: aws.String(name), QuotaCode: aws.String(code), Value: aws.Float64(v)}
}

// failPricing never answers.
type failPricing struct{}

func (failPricing) GetProducts(context.Context, *pricing.GetProductsInput, ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	return nil, errors.New("offline")
}
