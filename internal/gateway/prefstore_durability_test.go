package gateway_test

// GROUND SOURCE (real DB, real HTTP, restart-proven) for freerouter-cec: per-account SETTINGS
// (default provider prefs + data policy) and per-key DISPLAY NAMES are now DURABLE — they survive
// a process restart exactly as keys/balances do. This boots the REAL construction path
// (gateway.Build over a DURABLE SQLite file), saves settings + names one key over real HTTP,
// CLOSES the gateway, then REOPENS a second gateway over the SAME file and reads both back through
// it. Before freerouter-cec the product store was process-local (prefstore.Memory) and this would
// lose the settings + key name on the reopen; the durable prefstore wired into gateway.Build is
// what makes it survive.

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"context"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
)

func TestGateway_ProductPrefs_DurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "freerouter.db")

	build := func() *gateway.Gateway {
		gw, err := gateway.Build(ctx, gateway.Config{
			Backend:    "sqlite", // DURABLE — the shipped default
			DSN:        dsn,
			ListenAddr: ":0",
			Getenv:     func(string) string { return "" },
		})
		if err != nil {
			t.Fatalf("gateway.Build: %v", err)
		}
		return gw
	}

	// ---- process 1: sign up, save account settings, and name a minted sub-key ----
	gw := build()
	srv := httptest.NewServer(gw.Handler)
	client := srv.Client()

	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Prefs Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey

	// SAVE settings: an account-default provider object + a data-policy default.
	putBody := map[string]any{
		"provider":        map[string]any{"order": []string{"backup"}, "sort": "price"},
		"data_collection": "deny",
	}
	doJSON(t, client, http.MethodPut, srv.URL+"/api/v1/settings", bearer, putBody, http.StatusOK, nil)

	// NAME a sub-key: its display name is product metadata (prefstore), the key itself is metering's.
	var created struct {
		Data struct {
			Hash string `json:"hash"`
			Name string `json:"name"`
		} `json:"data"`
	}
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/keys", bearer,
		core.CreateKeyRequest{Name: "ci-bot"}, http.StatusCreated, &created)
	if created.Data.Name != "ci-bot" || created.Data.Hash == "" {
		t.Fatalf("create key: name=%q hash=%q; want name ci-bot, non-empty hash", created.Data.Name, created.Data.Hash)
	}
	keyHash := created.Data.Hash

	srv.Close()
	if err := gw.Close(); err != nil {
		t.Fatalf("close gw1: %v", err)
	}

	// ---- process 2: RESTART — a fresh gateway over the SAME file reads settings + key name back ----
	gw2 := build()
	defer gw2.Close()
	srv2 := httptest.NewServer(gw2.Handler)
	defer srv2.Close()
	client2 := srv2.Client()

	// Settings survived: GET reads the saved default provider object + data policy.
	var gotSettings struct {
		Data struct {
			Provider       map[string]any `json:"provider"`
			DataCollection string         `json:"data_collection"`
		} `json:"data"`
	}
	doJSON(t, client2, http.MethodGet, srv2.URL+"/api/v1/settings", bearer, nil, http.StatusOK, &gotSettings)
	if gotSettings.Data.DataCollection != "deny" {
		t.Fatalf("after restart data_collection = %q, want deny — settings did NOT survive the restart", gotSettings.Data.DataCollection)
	}
	if gotSettings.Data.Provider["sort"] != "price" {
		t.Fatalf("after restart provider default did not survive: %+v", gotSettings.Data.Provider)
	}

	// Key display name survived: GET /keys lists the named key by its non-secret hash.
	var list struct {
		Data []struct {
			Hash string `json:"hash"`
			Name string `json:"name"`
		} `json:"data"`
	}
	doJSON(t, client2, http.MethodGet, srv2.URL+"/api/v1/keys", bearer, nil, http.StatusOK, &list)
	var foundName string
	for _, k := range list.Data {
		if k.Hash == keyHash {
			foundName = k.Name
		}
	}
	if foundName != "ci-bot" {
		t.Fatalf("after restart key %q name = %q, want ci-bot — the per-key display name did NOT survive the restart", keyHash, foundName)
	}
}
