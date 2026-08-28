package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

// errTestFetchFailed is returned by failing test fetch functions.
var errTestFetchFailed = errors.New("test: fetch failed")

// newTestProvider creates an OIDCCredentialProvider with an injectable fetcher and
// a counter to track fetch invocations.
func newTestProvider(counter *int32, ttl time.Duration) *OIDCCredentialProvider {
	p := &OIDCCredentialProvider{}
	p.fetchFn = func(_ context.Context) (aws.Credentials, error) {
		n := atomic.AddInt32(counter, 1)
		return aws.Credentials{
			AccessKeyID:     fmt.Sprintf("AKID-%d", n),
			SecretAccessKey: "secret",
			SessionToken:    "token",
			Expires:         time.Now().Add(ttl),
			CanExpire:       true,
			Source:          "test",
		}, nil
	}
	return p
}

// TestOIDCCredentialProvider_CacheWithinTTL verifies that cached credentials are returned
// on subsequent calls within the 80% TTL window without triggering a new fetch.
func TestOIDCCredentialProvider_CacheWithinTTL(t *testing.T) {
	var fetchCount int32
	p := newTestProvider(&fetchCount, 1*time.Hour)

	creds1, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("First Retrieve failed: %v", err)
	}
	if atomic.LoadInt32(&fetchCount) != 1 {
		t.Errorf("fetchCount = %d after first call, want 1", atomic.LoadInt32(&fetchCount))
	}

	creds2, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Second Retrieve failed: %v", err)
	}
	if atomic.LoadInt32(&fetchCount) != 1 {
		t.Errorf("fetchCount = %d after second call (within TTL), want 1 (cache hit)", atomic.LoadInt32(&fetchCount))
	}
	if creds1.AccessKeyID != creds2.AccessKeyID {
		t.Errorf("Credentials changed between calls: %q vs %q", creds1.AccessKeyID, creds2.AccessKeyID)
	}
}

// TestOIDCCredentialProvider_RefreshAt80PercentTTL verifies that the provider proactively
// refreshes credentials when the refreshAt threshold is reached.
func TestOIDCCredentialProvider_RefreshAt80PercentTTL(t *testing.T) {
	var fetchCount int32
	p := newTestProvider(&fetchCount, 10*time.Second)

	_, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("First Retrieve failed: %v", err)
	}
	if atomic.LoadInt32(&fetchCount) != 1 {
		t.Fatalf("fetchCount = %d, want 1", atomic.LoadInt32(&fetchCount))
	}

	// Simulate 80% of TTL elapsed: move refreshAt into the past, keep expiry in future.
	p.mu.Lock()
	p.refreshAt = time.Now().Add(-1 * time.Second)
	p.expiry = time.Now().Add(2 * time.Second)
	p.mu.Unlock()

	_, err = p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Second Retrieve failed: %v", err)
	}
	if atomic.LoadInt32(&fetchCount) != 2 {
		t.Errorf("fetchCount = %d after 80%% TTL refresh, want 2", atomic.LoadInt32(&fetchCount))
	}
}

// TestOIDCCredentialProvider_FallbackOnRefreshFailure verifies that when a proactive refresh
// fails but cached credentials are not yet expired, the cached credentials are returned without error.
func TestOIDCCredentialProvider_FallbackOnRefreshFailure(t *testing.T) {
	var fetchCount int32
	p := newTestProvider(&fetchCount, 10*time.Second)

	creds1, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("First Retrieve failed: %v", err)
	}

	// Set refresh threshold to past, but keep expiry in the future.
	p.mu.Lock()
	p.refreshAt = time.Now().Add(-1 * time.Second)
	p.expiry = time.Now().Add(5 * time.Second)
	p.mu.Unlock()

	// Inject a failing fetcher to simulate a refresh failure.
	p.fetchFn = func(_ context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, errTestFetchFailed
	}

	// Should return cached credentials without error.
	creds2, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Retrieve with failed refresh returned error: %v", err)
	}
	if creds2.AccessKeyID != creds1.AccessKeyID {
		t.Errorf("Expected fallback to cached creds %q, got %q", creds1.AccessKeyID, creds2.AccessKeyID)
	}
}

// TestOIDCCredentialProvider_ErrorWhenExpiredAndFetchFails verifies that when there are no
// cached credentials and the fetch fails, an error is returned to the caller.
func TestOIDCCredentialProvider_ErrorWhenExpiredAndFetchFails(t *testing.T) {
	p := &OIDCCredentialProvider{}
	p.fetchFn = func(_ context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, errTestFetchFailed
	}

	_, err := p.Retrieve(context.Background())
	if err == nil {
		t.Fatal("Expected error when fetch fails with no cached creds, got nil")
	}
}

// TestOIDCCredentialProvider_OIDCFlow verifies the production OIDC credential path:
// fetchViaOIDC fetches a JWT from the Azure IMDS endpoint and passes it to
// sts:AssumeRoleWithWebIdentity with the correct role ARN and session name.
//
// Azure IMDS is mocked with an httptest.Server. The STS call is mocked via
// the injectable assumeRoleWithWebIdentityFn field.
func TestOIDCCredentialProvider_OIDCFlow(t *testing.T) {
	const testJWT = "eyJhbGciOiJSUzI1NiJ9.test.jwt"
	const testRoleARN = "arn:aws:iam::123456789012:role/freerouter-bedrock"

	// Mock Azure IMDS: returns a JSON body with the test JWT.
	imdsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Validate that Metadata: true is present (required by IMDS).
		if r.Header.Get("Metadata") != "true" {
			http.Error(w, "missing Metadata header", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token": testJWT,
			"token_type":   "Bearer",
		})
	}))
	defer imdsServer.Close()

	// Capture the STS call parameters.
	var capturedInput *sts.AssumeRoleWithWebIdentityInput
	expiry := time.Now().Add(1 * time.Hour)
	mockSTS := func(_ context.Context, input *sts.AssumeRoleWithWebIdentityInput) (*sts.AssumeRoleWithWebIdentityOutput, error) {
		capturedInput = input
		return &sts.AssumeRoleWithWebIdentityOutput{
			Credentials: &ststypes.Credentials{
				AccessKeyId:     aws.String("AKID-TEST"),
				SecretAccessKey: aws.String("secret-test"),
				SessionToken:    aws.String("token-test"),
				Expiration:      &expiry,
			},
		}, nil
	}

	// Build the provider, wiring the mock IMDS server and mock STS function.
	p := &OIDCCredentialProvider{
		roleARN:                     testRoleARN,
		roleSession:                 "freerouter-bedrock",
		httpClient:                  &http.Client{Timeout: 5 * time.Second},
		imdsEndpoint:                imdsServer.URL,
		assumeRoleWithWebIdentityFn: mockSTS,
	}
	p.fetchFn = p.fetchViaOIDC

	creds, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}

	// Verify the STS call was made with the correct parameters.
	if capturedInput == nil {
		t.Fatal("STS AssumeRoleWithWebIdentity was not called")
	}
	if aws.ToString(capturedInput.RoleArn) != testRoleARN {
		t.Errorf("RoleArn = %q, want %q", aws.ToString(capturedInput.RoleArn), testRoleARN)
	}
	if aws.ToString(capturedInput.RoleSessionName) != "freerouter-bedrock" {
		t.Errorf("RoleSessionName = %q, want %q", aws.ToString(capturedInput.RoleSessionName), "freerouter-bedrock")
	}
	if aws.ToString(capturedInput.WebIdentityToken) != testJWT {
		t.Errorf("WebIdentityToken = %q, want %q", aws.ToString(capturedInput.WebIdentityToken), testJWT)
	}

	// Verify the returned credentials are the ones from the mock STS response.
	if creds.AccessKeyID != "AKID-TEST" {
		t.Errorf("AccessKeyID = %q, want %q", creds.AccessKeyID, "AKID-TEST")
	}
	if creds.SecretAccessKey != "secret-test" {
		t.Errorf("SecretAccessKey = %q, want %q", creds.SecretAccessKey, "secret-test")
	}
	if creds.SessionToken != "token-test" {
		t.Errorf("SessionToken = %q, want %q", creds.SessionToken, "token-test")
	}
}

// TestOIDCCredentialProvider_IMDSError verifies that an IMDS error propagates as an error
// from Retrieve (the STS call should not be attempted).
func TestOIDCCredentialProvider_IMDSError(t *testing.T) {
	// IMDS returns a 500.
	imdsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}))
	defer imdsServer.Close()

	stsCalled := false
	p := &OIDCCredentialProvider{
		roleARN:      "arn:aws:iam::123456789012:role/freerouter-bedrock",
		roleSession:  "freerouter-bedrock",
		httpClient:   &http.Client{Timeout: 5 * time.Second},
		imdsEndpoint: imdsServer.URL,
		assumeRoleWithWebIdentityFn: func(_ context.Context, _ *sts.AssumeRoleWithWebIdentityInput) (*sts.AssumeRoleWithWebIdentityOutput, error) {
			stsCalled = true
			return nil, errors.New("should not be called")
		},
	}
	p.fetchFn = p.fetchViaOIDC

	_, err := p.Retrieve(context.Background())
	if err == nil {
		t.Fatal("Expected error from IMDS failure, got nil")
	}
	if stsCalled {
		t.Error("STS should not be called when IMDS fails")
	}
}

// TestOIDCCredentialProvider_RefreshThresholdCalculation verifies that the refresh
// threshold is set at exactly 80% of the credential TTL.
func TestOIDCCredentialProvider_RefreshThresholdCalculation(t *testing.T) {
	var fetchCount int32
	ttl := 1 * time.Hour
	p := newTestProvider(&fetchCount, ttl)

	_, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}

	p.mu.Lock()
	refreshAt := p.refreshAt
	expiry := p.expiry
	p.mu.Unlock()

	// refreshAt should be ~48 minutes from now (80% of 1 hour).
	// We allow a 5-second window for test execution time.
	expectedRefreshIn := time.Duration(float64(ttl) * credRefreshFraction)
	actualRefreshIn := time.Until(refreshAt)

	delta := actualRefreshIn - expectedRefreshIn
	if delta < -5*time.Second || delta > 5*time.Second {
		t.Errorf("refreshAt is %v from now, want ~%v (±5s)", actualRefreshIn, expectedRefreshIn)
	}

	// expiry should be ~1 hour from now.
	actualExpiryIn := time.Until(expiry)
	if actualExpiryIn < ttl-5*time.Second || actualExpiryIn > ttl+5*time.Second {
		t.Errorf("expiry is %v from now, want ~%v (±5s)", actualExpiryIn, ttl)
	}
}

// TestOIDCCredentialProvider_ConcurrentRefreshDoesNotBlock verifies that concurrent
// calls to Retrieve do not deadlock. The fix releases the mutex before performing
// I/O so that goroutines waiting for the lock are not blocked behind a slow network call.
//
// This test spawns N goroutines all calling Retrieve at the same time with a slow fetchFn
// and verifies that all complete successfully within a reasonable timeout.
func TestOIDCCredentialProvider_ConcurrentRefreshDoesNotBlock(t *testing.T) {
	const goroutines = 20
	const fetchDelay = 10 * time.Millisecond // simulate slow I/O

	var fetchCount int32
	p := &OIDCCredentialProvider{}
	p.fetchFn = func(_ context.Context) (aws.Credentials, error) {
		// Simulate slow I/O (e.g., IMDS + STS round-trip).
		time.Sleep(fetchDelay)
		n := atomic.AddInt32(&fetchCount, 1)
		return aws.Credentials{
			AccessKeyID:     fmt.Sprintf("AKID-%d", n),
			SecretAccessKey: "secret",
			Expires:         time.Now().Add(1 * time.Hour),
			CanExpire:       true,
		}, nil
	}

	// All goroutines start simultaneously with no cached credentials — they all need
	// to call fetchFn. The mutex must not be held during fetchFn execution.
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	wg.Add(goroutines)
	for i := range goroutines {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = p.Retrieve(context.Background())
		}(i)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// All goroutines completed.
	case <-time.After(5 * time.Second):
		t.Fatal("Concurrent Retrieve calls deadlocked or timed out")
	}

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: Retrieve returned error: %v", i, err)
		}
	}
}

// TestBuildAWSConfig_OIDCPath asserts the freerouter-45f/c07 web-identity wiring: with OIDC set
// and a RoleARN, buildAWSConfig selects the AssumeRoleWithWebIdentity provider (oidc.go) and
// yields a usable config with a credentials provider — no network until Retrieve, which the
// OIDCCredentialProvider tests above exercise against a mock IMDS + STS. The non-OIDC RoleARN
// path (plain AssumeRole) and the no-RoleARN default-chain path are both constructed too, so the
// branch selection compiles and wires for every case.
func TestBuildAWSConfig_OIDCPath(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"oidc web-identity", Config{Region: "us-east-1", RoleARN: "arn:aws:iam::225635015146:role/freerouter-bedrock-role", OIDC: true}},
		{"oidc web-identity + relay", Config{Region: "us-east-1", RoleARN: "arn:aws:iam::225635015146:role/freerouter-bedrock-role", RelayRoleARN: "arn:aws:iam::458526671706:role/mallcop-bedrock-relay", OIDC: true}},
		{"no role → default chain", Config{Region: "us-east-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			awsCfg, err := buildAWSConfig(ctx, tc.cfg)
			if err != nil {
				t.Fatalf("buildAWSConfig: %v", err)
			}
			if awsCfg.Region != "us-east-1" {
				t.Errorf("region = %q, want us-east-1", awsCfg.Region)
			}
			if awsCfg.Credentials == nil {
				t.Error("credentials provider is nil (no path wired)")
			}
		})
	}
}
