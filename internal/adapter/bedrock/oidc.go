package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// stsAssumeRoleWithWebIdentityFn is the signature for sts:AssumeRoleWithWebIdentity.
// Extracted for testing so tests can inject a mock without calling real AWS.
type stsAssumeRoleWithWebIdentityFn func(ctx context.Context, input *sts.AssumeRoleWithWebIdentityInput) (*sts.AssumeRoleWithWebIdentityOutput, error)

const (
	// credRefreshFraction is the TTL fraction at which credentials are proactively refreshed.
	// At 80% of TTL, we refresh to avoid using nearly-expired credentials.
	credRefreshFraction = 0.8

	// azureManagedIdentityEndpoint is the IMDS endpoint for Azure managed identity tokens.
	azureManagedIdentityEndpoint = "http://169.254.169.254/metadata/identity/oauth2/token"

	// azureManagedIdentityAPIVersion is the IMDS API version to request.
	azureManagedIdentityAPIVersion = "2018-02-01"
)

// credentialFetcher is a function that fetches fresh AWS credentials.
// The field is injectable for testing.
type credentialFetcher func(ctx context.Context) (aws.Credentials, error)

// OIDCCredentialProvider implements aws.CredentialsProvider.
// In production (Azure Functions), it fetches a JWT from the Azure managed identity IMDS endpoint,
// then calls sts:AssumeRoleWithWebIdentity to exchange it for temporary AWS credentials.
// In local dev (no managed identity), it falls back to the standard AWS credential chain.
//
// Credentials are cached in memory and refreshed proactively at 80% of their TTL.
// If refresh fails, existing credentials remain valid until expiry.
type OIDCCredentialProvider struct {
	roleARN      string
	roleSession  string
	region       string
	httpClient   *http.Client
	imdsEndpoint string // IMDS URL; defaults to azureManagedIdentityEndpoint in production

	// fetchFn is the credential acquisition function. Overridable for tests.
	fetchFn credentialFetcher

	// assumeRoleWithWebIdentityFn is the STS call function. Overridable for tests.
	// If nil, defaults to calling sts.NewFromConfig(cfg).AssumeRoleWithWebIdentity.
	assumeRoleWithWebIdentityFn stsAssumeRoleWithWebIdentityFn

	mu        sync.Mutex
	cached    *aws.Credentials
	expiry    time.Time
	refreshAt time.Time // proactive refresh threshold (80% of TTL)
}

// NewOIDCCredentialProvider creates a credential provider that uses Azure managed identity
// OIDC federation to assume the given AWS IAM role.
//
// roleARN is the ARN of the IAM role to assume via sts:AssumeRoleWithWebIdentity.
// region is the AWS region to use for the STS call.
// If roleARN is empty, the provider falls back to the standard AWS credential chain.
func NewOIDCCredentialProvider(roleARN, region string) *OIDCCredentialProvider {
	p := &OIDCCredentialProvider{
		roleARN:     roleARN,
		roleSession: "freerouter-bedrock",
		region:      region,
		httpClient:  &http.Client{Timeout: 10 * time.Second},
		// imdsEndpoint is intentionally empty here. fetchAzureManagedIdentityToken
		// checks IDENTITY_ENDPOINT (Azure App Service/Functions) at runtime.
		// Tests inject a mock URL directly via the imdsEndpoint field.
	}
	if roleARN == "" {
		p.fetchFn = p.fetchFromChain
	} else {
		p.fetchFn = p.fetchViaOIDC
	}
	return p
}

// Retrieve returns valid AWS credentials. Returns cached credentials if still fresh,
// or fetches new ones if the cache is expired or past the 80% TTL threshold.
//
// The implementation checks the cache under the lock, releases the lock before
// performing I/O (the STS/IMDS calls), then re-acquires the lock to write the
// updated credentials. This prevents holding the mutex across slow network operations
// while still being safe for concurrent callers.
//
// Implements aws.CredentialsProvider.
func (p *OIDCCredentialProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	now := time.Now()

	// --- Phase 1: read cache under lock ---
	p.mu.Lock()
	if p.cached != nil && now.Before(p.refreshAt) {
		// Still fresh: return immediately without releasing the lock held by defer.
		cached := *p.cached
		p.mu.Unlock()
		return cached, nil
	}

	// Capture state needed to decide what to do after we drop the lock.
	hasCached := p.cached != nil
	var snapshot aws.Credentials
	if hasCached {
		snapshot = *p.cached
	}
	expiry := p.expiry
	p.mu.Unlock()
	// --- Lock released: perform I/O without holding the mutex ---

	if hasCached && now.Before(expiry) {
		// Between 80% and 100% TTL: proactive refresh. Fall back to cached on failure.
		creds, err := p.fetchFn(ctx)
		if err != nil {
			log.Printf("bedrock: credential refresh failed (using existing until %s): %v", expiry.Format(time.RFC3339), err)
			return snapshot, nil
		}
		p.mu.Lock()
		p.setCached(creds)
		result := *p.cached
		p.mu.Unlock()
		return result, nil
	}

	// No cached credentials or they've expired — must fetch.
	creds, err := p.fetchFn(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("bedrock: cannot obtain AWS credentials: %w", err)
	}
	p.mu.Lock()
	p.setCached(creds)
	result := *p.cached
	p.mu.Unlock()
	return result, nil
}

// setCached stores credentials and computes the proactive refresh threshold (80% of TTL).
// Caller must hold p.mu.
func (p *OIDCCredentialProvider) setCached(creds aws.Credentials) {
	p.cached = &creds
	if !creds.Expires.IsZero() {
		p.expiry = creds.Expires
		ttl := time.Until(creds.Expires)
		p.refreshAt = time.Now().Add(time.Duration(float64(ttl) * credRefreshFraction))
	} else {
		// No expiry — treat as long-lived.
		p.expiry = time.Now().Add(365 * 24 * time.Hour)
		p.refreshAt = time.Now().Add(365 * 24 * time.Hour)
	}
}

// fetchFromChain loads credentials from the standard AWS credential chain.
// Used for local development (env vars, ~/.aws/credentials, instance profile).
func (p *OIDCCredentialProvider) fetchFromChain(ctx context.Context) (aws.Credentials, error) {
	opts := []func(*config.LoadOptions) error{}
	if p.region != "" {
		opts = append(opts, config.WithRegion(p.region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("loading default AWS config: %w", err)
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("retrieving credentials from chain: %w", err)
	}
	return creds, nil
}

// fetchViaOIDC obtains an Azure managed identity JWT and exchanges it for AWS credentials
// via sts:AssumeRoleWithWebIdentity.
func (p *OIDCCredentialProvider) fetchViaOIDC(ctx context.Context) (aws.Credentials, error) {
	// Step 1: get Azure managed identity JWT.
	token, err := p.fetchAzureManagedIdentityToken(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("fetching Azure managed identity token: %w", err)
	}

	// Step 2: load a base AWS config with anonymous credentials for the STS call.
	// AssumeRoleWithWebIdentity does not require existing AWS credentials.
	opts := []func(*config.LoadOptions) error{
		config.WithCredentialsProvider(aws.AnonymousCredentials{}),
	}
	if p.region != "" {
		opts = append(opts, config.WithRegion(p.region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("loading AWS config for STS: %w", err)
	}

	// Step 3: call sts:AssumeRoleWithWebIdentity directly with the fetched token.
	// Use the injectable function if provided (for tests), otherwise create a real client.
	assumeRoleFn := p.assumeRoleWithWebIdentityFn
	if assumeRoleFn == nil {
		stsClient := sts.NewFromConfig(cfg)
		assumeRoleFn = func(ctx context.Context, input *sts.AssumeRoleWithWebIdentityInput) (*sts.AssumeRoleWithWebIdentityOutput, error) {
			return stsClient.AssumeRoleWithWebIdentity(ctx, input)
		}
	}
	resp, err := assumeRoleFn(ctx, &sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(p.roleARN),
		RoleSessionName:  aws.String(p.roleSession),
		WebIdentityToken: aws.String(token),
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("sts:AssumeRoleWithWebIdentity: %w", err)
	}
	if resp.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("sts:AssumeRoleWithWebIdentity returned nil credentials")
	}

	creds := aws.Credentials{
		AccessKeyID:     aws.ToString(resp.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(resp.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(resp.Credentials.SessionToken),
		Source:          "OIDCCredentialProvider",
	}
	if resp.Credentials.Expiration != nil {
		creds.Expires = *resp.Credentials.Expiration
		creds.CanExpire = true
	}
	return creds, nil
}

// fetchAzureManagedIdentityToken calls the Azure managed identity token endpoint to get a
// JWT for AWS STS AssumeRoleWithWebIdentity.
//
// Three endpoint modes:
//  1. Test injection: p.imdsEndpoint is set explicitly — use it with the VM IMDS format
//     (Metadata: true header, api-version 2018-02-01). Tests inject a mock server this way.
//  2. Azure App Service / Functions: IDENTITY_ENDPOINT + IDENTITY_HEADER env vars are present —
//     use the App Service MSI format (X-IDENTITY-HEADER header, api-version 2019-08-01).
//  3. Azure VM IMDS fallback: 169.254.169.254 with Metadata: true header.
func (p *OIDCCredentialProvider) fetchAzureManagedIdentityToken(ctx context.Context) (string, error) {
	var endpoint, apiVersion, metadataHeader, identityHeader string

	if p.imdsEndpoint != "" {
		// Test injection: use VM IMDS format.
		endpoint = p.imdsEndpoint
		apiVersion = azureManagedIdentityAPIVersion
		metadataHeader = "true"
	} else if identityEndpoint := os.Getenv("IDENTITY_ENDPOINT"); identityEndpoint != "" {
		// Azure App Service / Functions: use App Service MSI format.
		// AZURE_CLIENT_ID must be included for user-assigned managed identities.
		endpoint = identityEndpoint
		apiVersion = "2019-08-01"
		identityHeader = os.Getenv("IDENTITY_HEADER")
	} else {
		// Azure VM IMDS fallback.
		endpoint = azureManagedIdentityEndpoint
		apiVersion = azureManagedIdentityAPIVersion
		metadataHeader = "true"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("building IMDS request: %w", err)
	}

	q := req.URL.Query()
	q.Set("api-version", apiVersion)
	// Azure AD Workload Identity Federation audience.
	// When resource=api://AzureADTokenExchange, Azure issues a v2.0 token where:
	//   aud = "api://AzureADTokenExchange"
	//   azp = <managed_identity_client_id>
	// AWS STS maps the :aud condition key to the azp claim for v2.0 Azure AD tokens,
	// so the trust policy condition "aud = <client_id>" validates against azp.
	//
	// For test injection (p.imdsEndpoint set), use the mock server's expected audience.
	if p.imdsEndpoint == "" {
		q.Set("resource", "api://AzureADTokenExchange")
		// Specify user-assigned managed identity by client ID.
		if clientID := os.Getenv("AZURE_CLIENT_ID"); clientID != "" {
			q.Set("client_id", clientID)
		}
	} else {
		q.Set("resource", "https://signin.amazonaws.com/")
	}
	req.URL.RawQuery = q.Encode()

	if metadataHeader != "" {
		req.Header.Set("Metadata", metadataHeader)
	}
	if identityHeader != "" {
		req.Header.Set("X-IDENTITY-HEADER", identityHeader)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("IMDS request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("IMDS returned status %d", resp.StatusCode)
	}

	var result struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding IMDS response: %w", err)
	}
	if result.AccessToken == "" {
		return "", fmt.Errorf("IMDS response missing access_token")
	}
	return result.AccessToken, nil
}
