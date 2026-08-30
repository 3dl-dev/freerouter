// Package bedrock is an adapter.Provider for AWS Bedrock, spoken over the Bedrock **Converse**
// API (a first-class, bespoke adapter — Bedrock is not an OpenAI-compatible HTTP vendor, so it
// cannot ride the generic descriptor-driven path). It is real marketplace breadth from a
// provider the portfolio already pays for: the curated Claude / Nova / Llama / DeepSeek / Qwen
// families served through Converse.
//
// Two things make this adapter shaped unlike the HTTP adapters (groq, pollinations):
//
//   - The credential is the AWS SDK CLIENT, not a bearer string on the wire. Auth.Scheme is
//     "none": the ctx credential (adapter.ProviderCredential) is IGNORED, and ApplyAuth is a
//     no-op. The AWS credential lives in the SDK client held on the Adapter, resolved from the
//     region + optional role ARNs at New() time. Un-bypassability therefore comes from the
//     reservation handle the router must hold (internal/core/egress.go), NOT from a credential
//     string — the gateway registers a non-empty SENTINEL operator credential for "bedrock" so
//     Meter.Credential succeeds; because the scheme is "none" the sentinel value is never used.
//
//   - Discovery is STATIC and curated (models.go), not live: ListFoundationModels returns
//     non-Converse, unpriced models, so the catalog is a hand-maintained seed instead.
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost, stores
// no usage, models no tenant, and holds no byok field. Token counts on the Converse response
// are RELAYED into the OpenAI usage envelope so the router can Settle; the in-repo meter
// owns the billed unit at egress. This package does NOT import internal/meter.
package bedrock

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// Slug is this vendor's routing id (oracle §1.4 provider slug) and the vendor a credential is
// resolved under at egress. It is NOT the author prefix of a model id: Bedrock serves author-
// namespaced ids (anthropic/…, amazon/…, meta-llama/…), never bedrock/…, so never join the two
// (freerouter-e36).
const Slug = "bedrock"

// DefaultRegion is used when the New config carries no region and AWS_REGION is unset.
const DefaultRegion = "us-east-1"

// ConverseAPI is the mockable slice of the Bedrock runtime client this adapter needs for
// buffered completions. A FAKE implementing this drives bedrock_test.go with no AWS network.
type ConverseAPI interface {
	Converse(ctx context.Context, in *bedrockruntime.ConverseInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error)
}

// ConverseStreamAPI is the streaming counterpart. It returns the SDK's event-stream reader
// (*bedrockruntime.ConverseStreamEventStream) — which has an exported constructor
// (bedrockruntime.NewConverseStreamEventStream) a fake sets a scripted Reader on — rather than
// the ConverseStreamOutput wrapper whose event stream cannot be built from outside the SDK.
type ConverseStreamAPI interface {
	ConverseStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamEventStream, error)
}

// Adapter implements adapter.Provider against Bedrock Converse. The SDK clients ARE the
// credential; there is no bearer field and no key on the wire.
type Adapter struct {
	converse ConverseAPI
	stream   ConverseStreamAPI
	// now is injectable so tests get deterministic Created timestamps.
	now func() time.Time
}

// Config configures New. Region defaults to AWS_REGION then DefaultRegion. RoleARN (optional)
// is assumed via STS; RelayRoleARN (optional, requires RoleARN) chains a second hop — the
// two-hop relay for a tenant account with no Bedrock quota calling through a management-account
// relay role. With neither ARN set, the default AWS credential chain is used.
//
// OIDC selects the Azure-managed-identity → AWS web-identity exchange for the FIRST hop: RoleARN
// is assumed via sts:AssumeRoleWithWebIdentity using a JWT minted from the Function App's managed
// identity (oidc.go), instead of a plain sts:AssumeRole off an ambient credential chain that does
// not exist on Azure Functions. The gateway sets it when AZURE_CLIENT_ID is present. RelayRoleARN
// still chains a plain sts:AssumeRole from the web-identity credentials (the quota relay).
type Config struct {
	Region       string
	RoleARN      string
	RelayRoleARN string
	OIDC         bool
}

// New builds an Adapter with real Bedrock runtime clients from the AWS config the Config
// resolves. It performs no network call itself; the first Converse/ConverseStream does.
func New(ctx context.Context, cfg Config) (*Adapter, error) {
	awsCfg, err := buildAWSConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	client := bedrockruntime.NewFromConfig(awsCfg)
	return &Adapter{
		converse: client,
		stream:   bedrockStreamClient{client: client},
		now:      time.Now,
	}, nil
}

// NewWithClients builds an Adapter over caller-supplied Converse clients instead of the AWS
// SDK-resolved ones. It is the injection seam for wiring a FAKE Converse client (no AWS network)
// through the gateway boot in tests, mirroring New()'s shape; production uses New(), which
// resolves the real SDK client from the region + optional role chain. Either client may be nil
// when only one direction (buffered vs. streaming) is exercised. This constructs no credential
// and touches no network — the boundary is unchanged: the adapter still never meters.
func NewWithClients(converse ConverseAPI, stream ConverseStreamAPI) *Adapter {
	return &Adapter{converse: converse, stream: stream, now: time.Now}
}

// buildAWSConfig loads the base AWS config for the region and layers the optional assume-role
// hops. Kept separate so New stays a thin constructor.
func buildAWSConfig(ctx context.Context, cfg Config) (aws.Config, error) {
	region := cfg.Region
	if region == "" {
		region = DefaultRegion
	}
	// Hop 1: obtain the (tenant) role's credentials. On Azure (OIDC) this is
	// sts:AssumeRoleWithWebIdentity via the managed-identity JWT (oidc.go) — the only way to get
	// AWS creds on a Function App, which has no ambient credential chain. Otherwise it is a plain
	// sts:AssumeRole off the default chain (local dev / static keys), or the default chain itself
	// when no RoleARN is set.
	var roleCfg aws.Config
	switch {
	case cfg.RoleARN == "":
		base, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
		if err != nil {
			return aws.Config{}, fmt.Errorf("bedrock: load AWS config: %w", err)
		}
		return base, nil
	case cfg.OIDC:
		// Azure managed identity → AWS web-identity. The provider mints the Azure JWT and calls
		// AssumeRoleWithWebIdentity(RoleARN) itself, caching + refreshing the returned creds.
		oidc := NewOIDCCredentialProvider(cfg.RoleARN, region)
		c, err := config.LoadDefaultConfig(ctx,
			config.WithRegion(region),
			config.WithCredentialsProvider(aws.NewCredentialsCache(oidc)),
		)
		if err != nil {
			return aws.Config{}, fmt.Errorf("bedrock: web-identity config for %q: %w", cfg.RoleARN, err)
		}
		roleCfg = c
	default:
		base, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
		if err != nil {
			return aws.Config{}, fmt.Errorf("bedrock: load AWS config: %w", err)
		}
		stsClient := sts.NewFromConfig(base)
		roleProvider := stscreds.NewAssumeRoleProvider(stsClient, cfg.RoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "freerouter-bedrock"
		})
		c, err := config.LoadDefaultConfig(ctx,
			config.WithRegion(region),
			config.WithCredentialsProvider(aws.NewCredentialsCache(roleProvider)),
		)
		if err != nil {
			return aws.Config{}, fmt.Errorf("bedrock: assume role %q: %w", cfg.RoleARN, err)
		}
		roleCfg = c
	}
	if cfg.RelayRoleARN == "" {
		return roleCfg, nil
	}
	// Hop 2: chain from the tenant role to the relay role that holds Bedrock quota.
	relaySTS := sts.NewFromConfig(roleCfg)
	relayProvider := stscreds.NewAssumeRoleProvider(relaySTS, cfg.RelayRoleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = "freerouter-bedrock-relay"
	})
	relayCfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion(region),
		config.WithCredentialsProvider(aws.NewCredentialsCache(relayProvider)),
	)
	if err != nil {
		return aws.Config{}, fmt.Errorf("bedrock: assume relay role %q: %w", cfg.RelayRoleARN, err)
	}
	return relayCfg, nil
}

// bedrockStreamClient adapts a *bedrockruntime.Client to ConverseStreamAPI by unwrapping the
// ConverseStreamOutput to its underlying event-stream reader (the shape a fake can construct).
type bedrockStreamClient struct {
	client *bedrockruntime.Client
}

func (b bedrockStreamClient) ConverseStream(ctx context.Context, in *bedrockruntime.ConverseStreamInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamEventStream, error) {
	out, err := b.client.ConverseStream(ctx, in, optFns...)
	if err != nil {
		return nil, err
	}
	return out.GetStream(), nil
}

func (a *Adapter) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// Descriptor returns Bedrock's normalized provider descriptor. It declares the SDK-driven,
// keyless-on-the-wire shape: no BaseURL (there is no HTTP root — the SDK owns the endpoint),
// Auth.Scheme "none" (the credential is the SDK client, not a ctx string), SSE-equivalent
// streaming, and STATIC discovery (the curated catalog). No secret and no key_env — the AWS
// credential is resolved by the SDK from the environment/role chain at New(), never carried here.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "AWS Bedrock",
		IconURL:     "",
		BaseURL:     "", // SDK-driven; no OpenAI-compatible HTTP root
		Auth: adapter.Auth{
			// "none": the AWS credential is the SDK client held on the adapter, not a bearer
			// on the ctx. ApplyAuth is a no-op; the router's sentinel credential for "bedrock"
			// only satisfies Meter.Credential — its value is never presented upstream.
			Scheme:           "none",
			CredentialSource: "operator",
		},
		OpenAICompat: adapter.OpenAICompat{
			// No HTTP paths: Converse is an SDK call, not a POST to a path. The compat block
			// still declares the product-visible capabilities and discovery mode.
			Streaming:       "sse",
			Discovery:       "static",
			Supports:        []string{"tools", "tool_choice", "stream", "system", "image"},
			FieldMap:        map[string]string{},
			FinishReasonMap: map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "zero",
			TrainsOnPrompts: false,
			TosURL:          "https://aws.amazon.com/service-terms/",
			Regions:         []string{"us"},
		},
	}
}

// Models returns the curated Converse catalog (static; no network). Each entry is stamped with
// the operator's declared LIST PRICE (models.go), seeded from forge models.yaml.
func (a *Adapter) Models(_ context.Context) ([]adapter.Model, error) {
	return curatedModels(), nil
}

// Chat performs one non-streaming Converse round-trip. It resolves the request model id to the
// upstream bedrock id, translates OpenAI→Converse, calls the SDK client, and translates
// Converse→OpenAI. It computes NO cost; the returned usage relays Bedrock's token counts.
func (a *Adapter) Chat(ctx context.Context, in adapter.ChatRequest) (adapter.ChatResponse, error) {
	if a.converse == nil {
		return adapter.ChatResponse{}, errors.New("bedrock: no Converse client configured")
	}
	modelID := bedrockIDFor(in.Model)
	sdkIn, err := buildConverseInput(modelID, in)
	if err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("bedrock: build converse input: %w", err)
	}
	out, err := a.converse.Converse(ctx, sdkIn)
	if err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("bedrock: converse: %w", err)
	}
	created := a.clock().Unix()
	id := "chatcmpl-bedrock-" + fmt.Sprint(created)
	// Stamp the REQUEST model (Bedrock does not echo it) so the client sees what it asked for.
	return converseToResponse(out, in.Model, created, id)
}

// ChatStream performs a streaming Converse round-trip, invoking sink per normalized OpenAI
// chunk as the SDK event stream yields events (flush-per-event; no accumulation). A final
// chunk carries the relayed usage envelope (from the Bedrock metadata event) so the router can
// Settle against provider-reported token counts.
func (a *Adapter) ChatStream(ctx context.Context, in adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	if a.stream == nil {
		return errors.New("bedrock: no ConverseStream client configured")
	}
	modelID := bedrockIDFor(in.Model)
	sdkIn, err := buildConverseStreamInput(modelID, in)
	if err != nil {
		return fmt.Errorf("bedrock: build converse-stream input: %w", err)
	}
	es, err := a.stream.ConverseStream(ctx, sdkIn)
	if err != nil {
		return fmt.Errorf("bedrock: converse stream: %w", err)
	}
	defer es.Close() //nolint:errcheck

	created := a.clock().Unix()
	st := newStreamState(in.Model, created)
	for ev := range es.Events() {
		chunks, err := st.mapEvent(ev)
		if err != nil {
			return err
		}
		for _, c := range chunks {
			if err := sink(c); err != nil {
				return err
			}
		}
	}
	if err := es.Err(); err != nil {
		return fmt.Errorf("bedrock: stream: %w", err)
	}
	return nil
}

// Compile-time assertion that the adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
