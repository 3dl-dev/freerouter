// Package contract holds the descriptor-accept SIGNATURE types
// (Stage/DescriptorSubmission/Result) that internal/onboardsvc.Service.AcceptDescriptor is
// driven through.
//
// WHY THIS PACKAGE EXISTS (import-cycle break, freerouter-reg): peer discovery
// (internal/peer/worker.go) needs to admit a discovered peer as a routable
// *internal/adapter/peer.Adapter (carrying settlement), not a *generic.Adapter. That
// construction has to happen where the descriptor-accept pipeline hot-registers into the live
// catalog — internal/onboardsvc.Service.AcceptDescriptor — so onboardsvc must import
// internal/adapter/peer. internal/adapter/peer already imports internal/peer (for
// internal/peer.Transport). If internal/peer also imported onboardsvc (as it used to, for the
// Onboarder interface's DescriptorSubmission/Result types), that closes a cycle:
// internal/peer -> onboardsvc -> internal/adapter/peer -> internal/peer.
//
// Go idiom is to define an interface where it is consumed, not where it is implemented — the
// Onboarder interface belongs in internal/peer (the consumer), not onboardsvc (the
// implementer). But the interface's method signature still needs the DescriptorSubmission/
// Result/Stage types, so those move here too: a neutral, dependency-light package (stdlib +
// adapter + onboarding only — never onboardsvc, never internal/peer, never
// internal/adapter/peer) that both internal/peer and onboardsvc can import without cycling.
//
// onboardsvc re-exports these via type ALIASES (Stage = contract.Stage, etc.) so its existing
// public API — used by cmd/vendorgen, internal/gateway's descriptor-accept tests, and
// internal/conformance — is completely unchanged; onboardsvc.Result IS contract.Result, the
// same type, not a converted copy.
package contract

import (
	"encoding/json"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/onboarding"
)

// Stage marks how far an onboarding attempt got — for a precise pass/fail report and for
// mapping to an HTTP status.
type Stage string

const (
	StageGenerate Stage = "generate" // the generator (Claude) failed to produce a descriptor
	StageGate     Stage = "gate"     // Validate / live probe / seam-metering proof rejected it
	StagePersist  Stage = "persist"  // gated OK but the durable write failed
	StageLive     Stage = "live"     // passed the gate and is now stored routable
)

// DescriptorSubmission is the body of the descriptor-accept endpoint/call. Descriptor is the
// COMPLETE adapter.Onboarding bundle (an external agent's off-platform generation, or — for a
// federated peer — internal/peer/ad.go's adaptation of a signed nostr ad), carried as raw JSON
// so onboarding.ValidateRaw can scan the exact bytes for an injected metering/tenant key. Secret
// is the provider-submitted vendor credential, used ONLY for the live probe + the seam
// credential registration — never persisted, never echoed.
type DescriptorSubmission struct {
	Descriptor json.RawMessage `json:"descriptor"`
	Secret     string          `json:"secret,omitempty"`
}

// Result is the outcome of one onboarding/descriptor-accept attempt.
type Result struct {
	Stage      Stage
	Onboarding adapter.Onboarding     // the generated/submitted (and, when live, persisted) bundle
	Probe      onboarding.ProbeReport // live-probe findings (populated once the probe ran)
	Seam       onboarding.SeamReport  // the settled seam-metering proof (populated on live)
}
