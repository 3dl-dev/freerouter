package host

import (
	"context"
	"fmt"
	"net/http"
	"os"
)

// AzureFuncPortEnv is the environment variable the Azure Functions host injects to
// tell a custom handler which local port to listen on.
const AzureFuncPortEnv = "FUNCTIONS_CUSTOMHANDLER_PORT"

// AzureFuncAdapter is the Azure Functions Flex Consumption (FC1) custom-handler
// adapter. Its ENTIRE Azure coupling is: read FUNCTIONS_CUSTOMHANDLER_PORT and
// serve the same core handler there (serverless-hosting.md §4 — "there is no Azure
// SDK in the request path"). Everything else that makes streaming + scale-to-zero
// work on FC1 lives OUTSIDE the binary, in the deploy artifacts inherited verbatim
// from forge:
//
//   - deploy/azure/host.json  — customHandler + enableProxyingHttpRequest:true so
//     the Functions host proxies the raw request/response to this port (the Go
//     server owns the real ResponseWriter, so per-event flushes stream through).
//   - deploy/azure/function.json — catch-all httpTrigger route "{*route}", anonymous
//     auth (freerouter authenticates in-handler).
//   - deploy/azure/main.bicep — plan FC1/FlexConsumption, custom runtime, NO
//     alwaysReady (scale-to-zero), no WEBSITE_RUN_FROM_PACKAGE (forbidden on FC1).
//
// A LIVE Azure deploy is operator-reserved; this adapter is build-verified only.
type AzureFuncAdapter struct{}

// Name identifies this adapter.
func (a AzureFuncAdapter) Name() string { return "azure-functions-fc1" }

// Serve reads the Azure-injected port and serves the core handler there. The port
// env var is required under the Functions host; its absence is a hard error so a
// misconfigured deploy fails loudly rather than binding a wrong port.
func (a AzureFuncAdapter) Serve(ctx context.Context, h http.Handler) error {
	port := os.Getenv(AzureFuncPortEnv)
	if port == "" {
		return fmt.Errorf("%s not set: the Azure Functions custom handler must be launched by the Functions host", AzureFuncPortEnv)
	}
	return serveHTTP(ctx, ":"+port, h, a.Name())
}

// IsAzureFunctionsEnv reports whether the process is running as an Azure Functions
// custom handler (the host injects AzureFuncPortEnv). Used by Select.
func IsAzureFunctionsEnv() bool {
	return os.Getenv(AzureFuncPortEnv) != ""
}

// Select picks the adapter for the current environment: the Azure FC1 adapter when
// the Functions host is present, otherwise the local/container adapter bound to
// localAddr. New serverless hosts extend this switch; the core is untouched.
func Select(localAddr string) Adapter {
	if IsAzureFunctionsEnv() {
		return AzureFuncAdapter{}
	}
	return LocalAdapter{Addr: localAddr}
}
