package peer

import (
	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
)

// MeterStager is the onboardsvc.GateStager the discovery Worker's Service should be built with in
// production — identical in shape to internal/gateway's private runtimeStager (freerouter reuses
// the exact same two calls the cold-start/live onboarding paths make; it is not reimplemented, only
// mirrored because the gateway's is unexported). It stages the linked meter for a candidate peer
// descriptor's seam-metering proof: register the (peer-scoped) credential under the vendor slug so
// Meter.Credential resolves at egress, and price the probe model so EstimateMicro/Settle have a
// rate.
type MeterStager struct {
	RT *metering.Runtime
}

// StageProbe registers the probe credential and prices the probe model on the live meter.
func (s MeterStager) StageProbe(vendor, secret, modelID string, listPrice adapter.Pricing) {
	s.RT.SetOperatorCredential(vendor, secret)
	s.RT.SetPrice(modelID, catalog.ListPriceToMeterPrice(listPrice))
}
