package core

import (
	"net/http"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// modelsResponse mirrors the oracle GET /models envelope: {"data":[<model>...]} (§1.3).
type modelsResponse struct {
	Data []adapter.Model `json:"data"`
}

// handleModels serves GET /models as the OpenRouter-parity catalog surface (oracle §1.3),
// sourced from the provider catalog. It is read-only routing/display metadata — no metering,
// no per-tenant data. In stub mode (no catalog) it returns an empty, well-formed envelope so
// drop-in clients still parse a valid response.
func handleModels(w http.ResponseWriter, _ *http.Request, cfg *Config) {
	models := []adapter.Model{}
	if cfg.Catalog != nil {
		models = cfg.Catalog.Models()
	}
	if models == nil {
		models = []adapter.Model{}
	}
	// Derive the oracle-required `links` (model-endpoints URL) now that the per-model
	// endpoints read route exists (parity epic #5). It is freerouter routing metadata — the
	// path to THIS gateway's /endpoints surface for the model — so the gateway derives it
	// rather than the adapter. Models() returned a defensive copy, so this mutation is local.
	for i := range models {
		links := adapter.ModelLinks{Details: modelEndpointsPath(models[i].ID)}
		models[i].Links = &links
		// EgressWire (adapter.Model) is the JSON-serializable carrier a descriptor
		// submission (operator HTTP, or a federated peer ad) uses to get its wire id past
		// onboarding.ValidateRaw's json.Unmarshal onto Egress — it must never itself reach
		// GET /models (same boundary Egress/Quantization answer to, oracle §1.3 has no such
		// field). Models() returned a defensive copy, so this mutation is local.
		models[i].EgressWire = ""
	}
	writeJSON(w, http.StatusOK, modelsResponse{Data: models})
}

// modelEndpointsPath is the oracle model-object `links.details` value: the per-model
// endpoints read route (GET /api/v1/models/:author/:slug/endpoints) for this model id.
func modelEndpointsPath(modelID string) string {
	return "/api/v1/models/" + modelID + "/endpoints"
}
