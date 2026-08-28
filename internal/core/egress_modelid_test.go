package core_test

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/metering"
)

// TestEgress_SendsVendorNativeModelID is the freerouter-45f regression guard: a routed chat
// must POST the ENDPOINT's vendor-native wire id (Model.Egress → Endpoint.EgressModelID), NOT
// the slug-prefixed catalog id the client requested and the meter prices/settles against.
//
// The bug it locks out: routing built the adapter request once from req.Model (the catalog id)
// and sent it to every candidate, so a real vendor received e.g. "deepinfra/meta-llama/…" and
// 404'd (the wire expects the bare "meta-llama/…"). Mock upstreams accept any string, so only a
// capturing fake — asserting the exact model that reached the wire — catches it.
func TestEgress_SendsVendorNativeModelID(t *testing.T) {
	const (
		vendor  = "deepinfra"
		catalog = "deepinfra/meta-llama/Meta-Llama-3.1-8B-Instruct-Turbo" // what the client requests + the meter prices
		native  = "meta-llama/Meta-Llama-3.1-8B-Instruct-Turbo"           // what the vendor expects on the wire
	)

	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			f := metertest.New(t)
			price := metering.Price{InputPerMTok: 1.0, OutputPerMTok: 2.0}
			f.Runtime.SetPrice(catalog, price)
			f.Runtime.SetPrice(vendor+"|"+catalog, price)
			f.Runtime.SetOperatorCredential(vendor, "sk-deepinfra")

			prov := &fakeProvider{
				vendor:   vendor,
				modelID:  catalog,
				egress:   native,
				price:    adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
				chatResp: goodResp(fbPromptTok, fbComplTok),
			}
			cat := fbCatalog(t, prov)

			srv := httptest.NewServer(fbHandler(f, cat))
			defer srv.Close()

			body := map[string]any{
				"model":    catalog,
				"messages": []map[string]any{{"role": "user", "content": "ping"}},
			}
			if stream {
				body["stream"] = true
			}
			b, _ := json.Marshal(body)
			resp := fbPost(t, srv, string(b))
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			// Drain so the (streaming) handler finishes egress before we read the captured id.
			_, _ = io.Copy(io.Discard, resp.Body)

			if got := prov.wireModel(); got != native {
				t.Fatalf("router POSTed model %q, want the vendor-native id %q (not the catalog id %q)", got, native, catalog)
			}
		})
	}
}
