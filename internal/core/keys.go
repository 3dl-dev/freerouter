package core

// keys.go serves freerouter's API-KEY MANAGEMENT surface (OpenRouter-parity epic #8, the oracle
// key-provisioning API GET/POST /api/v1/keys + GET/PATCH/DELETE /api/v1/keys/{hash}). Today a
// tenant has exactly ONE key (minted at signup); this lets a tenant create/list/disable/delete
// multiple NAMED keys under its account — OpenRouter's "multiple keys, one credit pool" model.
//
// ORCHESTRATION, not reimplementation: the KEY ITSELF (token hash → account, auth, per-key
// budget, revocation) lives in the metering library, reached through the meter.Provisioner seam
// (MintSubKey/ListSubKeys/RevokeSubKey). The only PRODUCT data freerouter holds is a key's human
// NAME + created-at, in the injected ProductStore (products.go), keyed by the key's non-secret
// token hash. freerouter stands up no key table.
//
// C-19 — NO SECRET READ-BACK: the raw key is returned EXACTLY ONCE, in the POST-create response's
// `key` field, and never again. Every read surface (GET list, PATCH result) returns only the
// non-secret token hash + a masked, hash-derived label — never the secret. The metering library
// exposes no raw-token read path at all (it stores only the SHA-256 hash), so this is structural.
//
// ORACLE SHAPE (confirmed vs openrouter.ai/docs, key-provisioning API): a key object carries
// {hash, name, label, limit, limit_remaining, usage, disabled, created_at, include_byok_in_limit};
// create takes {name, limit?} and returns {data:<key object>, key:"<raw once>"}; PATCH takes
// {name?, disabled?}. Fields freerouter cannot yet source truthfully (limit_remaining, the
// usage_{daily,weekly,monthly} windows, byok_usage) are OMITTED/null, tracked as the accepted
// parity baseline pending endpoint/usage telemetry (epic #3) — never fabricated.

import (
	"encoding/json"
	"math"
	"net/http"
	"time"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// keyObject is one key in the oracle key-provisioning shape. limit is the per-key MONTHLY USD
// cap (null = unlimited); usage is the settled cost attributed to this key (all-time); label is a
// masked, NON-SECRET, hash-derived display handle (never a slice of the live secret — freerouter
// stores no raw key). limit_remaining is null (precise per-window remaining is epic #3/#10).
type keyObject struct {
	Hash               string   `json:"hash"`
	Name               string   `json:"name"`
	Label              string   `json:"label"`
	Limit              *float64 `json:"limit"`
	LimitRemaining     *float64 `json:"limit_remaining"`
	Usage              float64  `json:"usage"`
	Disabled           bool     `json:"disabled"`
	CreatedAt          *string  `json:"created_at"`
	IncludeBYOKInLimit bool     `json:"include_byok_in_limit"`
}

// keyListResponse mirrors the oracle GET /keys envelope {"data":[<key object>]}.
type keyListResponse struct {
	Data []keyObject `json:"data"`
}

// keyCreateResponse mirrors the oracle POST /keys envelope: the key object PLUS the one-time raw
// key. `key` is present ONLY here, only at creation (C-19), and never on any read path.
type keyCreateResponse struct {
	Data keyObject `json:"data"`
	Key  string    `json:"key"`
}

// keyObjectResponse mirrors the oracle single-key envelope {"data":<key object>} (PATCH result).
type keyObjectResponse struct {
	Data keyObject `json:"data"`
}

// CreateKeyRequest is the body for POST /api/v1/keys. Name is the human label for the new key;
// Limit is an optional per-key credit cap in USD (mapped to a whole-USD MONTHLY budget the
// metering library enforces per key). A zero/absent limit mints an unlimited-budget sub-key.
type CreateKeyRequest struct {
	Name  string   `json:"name"`
	Limit *float64 `json:"limit"`
}

// PatchKeyRequest is the body for PATCH /api/v1/keys/{hash}. Both fields are optional: Name
// renames the key (product metadata); Disabled:true disables it (a one-way revoke through the
// metering library — a disabled key can no longer authenticate). Disabled:false is a no-op
// (re-enabling a revoked key is intentionally unsupported — a disabled key stays disabled).
type PatchKeyRequest struct {
	Name     *string `json:"name"`
	Disabled *bool   `json:"disabled"`
}

// handleCreateKey mints a NEW named key under the caller's tenant account through the provisioner
// (→ metering library), stores its product NAME, and returns the raw key EXACTLY ONCE (C-19).
func handleCreateKey(prov frmeter.Provisioner, products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var req CreateKeyRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
				writeAPIError(w, http.StatusBadRequest, "invalid create-key body")
				return
			}
		}
		limitUSD := limitToMonthlyUSD(req.Limit)
		if req.Limit != nil && *req.Limit < 0 {
			writeAPIError(w, http.StatusBadRequest, "limit must not be negative")
			return
		}

		rawKey, hash, err := prov.MintSubKey(r.Context(), t.AccountID(), t.ParentAccountID(), limitUSD)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		now := time.Now().UTC()
		if err := products.SetKeyMeta(r.Context(), hash, KeyMeta{Name: req.Name, CreatedAt: now}); err != nil {
			// The key is already minted; a metadata write failure must not lose the one-time
			// key. Surface it as a 500 but still WITHOUT the secret leaking anywhere else.
			writeAPIError(w, http.StatusInternalServerError, "key created but naming failed")
			return
		}
		obj := keyObject{
			Hash:      hash,
			Name:      req.Name,
			Label:     keyLabel(hash),
			Limit:     limitUSDToFloat(limitUSD),
			Usage:     0,
			Disabled:  false,
			CreatedAt: rfc3339Ptr(now),
		}
		writeJSON(w, http.StatusCreated, keyCreateResponse{Data: obj, Key: rawKey})
	}
}

// handleListKeys lists every key under the caller's tenant account (the original signup key
// included), joining each key's metering posture (hash/limit/usage/disabled) with its product
// NAME. It returns NO secret (C-19) — only non-secret hashes + masked labels.
func handleListKeys(prov frmeter.Provisioner, products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		subs, err := prov.ListSubKeys(r.Context(), t.AccountID())
		if err != nil {
			writeMeterError(w, err)
			return
		}
		items := make([]keyObject, 0, len(subs))
		for _, sk := range subs {
			items = append(items, subKeyToObject(r, products, sk))
		}
		writeJSON(w, http.StatusOK, keyListResponse{Data: items})
	}
}

// handlePatchKey renames and/or disables one key (addressed by its non-secret token hash). A
// rename updates product metadata; disabled:true revokes the key through the metering library.
func handlePatchKey(prov frmeter.Provisioner, products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		hash := r.PathValue("hash")
		sk, found, err := findAccountKey(r, prov, t.AccountID(), hash)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, "no such key under this account")
			return
		}
		var req PatchKeyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
			writeAPIError(w, http.StatusBadRequest, "invalid patch-key body")
			return
		}
		if req.Name != nil {
			meta, _, _ := products.KeyMeta(r.Context(), hash)
			meta.Name = *req.Name
			if meta.CreatedAt.IsZero() {
				meta.CreatedAt = time.Now().UTC()
			}
			if err := products.SetKeyMeta(r.Context(), hash, meta); err != nil {
				writeAPIError(w, http.StatusInternalServerError, "rename failed")
				return
			}
		}
		if req.Disabled != nil && *req.Disabled {
			if err := prov.RevokeSubKey(r.Context(), hash); err != nil {
				writeMeterError(w, err)
				return
			}
			sk.Disabled = true
		}
		writeJSON(w, http.StatusOK, keyObjectResponse{Data: subKeyToObject(r, products, sk)})
	}
}

// handleDeleteKey deletes (revokes) one key by its non-secret token hash and drops its product
// metadata. A deleted key can no longer authenticate (a one-way revoke in the metering library).
func handleDeleteKey(prov frmeter.Provisioner, products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		hash := r.PathValue("hash")
		_, found, err := findAccountKey(r, prov, t.AccountID(), hash)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, "no such key under this account")
			return
		}
		if err := prov.DeleteSubKey(r.Context(), hash); err != nil {
			writeMeterError(w, err)
			return
		}
		_ = products.DeleteKeyMeta(r.Context(), hash)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"hash": hash, "deleted": true}})
	}
}

// findAccountKey looks up one of the caller's own keys by token hash, so PATCH/DELETE can only
// ever touch a key that resolves to the CALLER's account — a tenant cannot address another
// tenant's key even knowing its hash. Returns found=false when the hash is not one of theirs.
func findAccountKey(r *http.Request, prov frmeter.Provisioner, accountID, hash string) (frmeter.SubKey, bool, error) {
	subs, err := prov.ListSubKeys(r.Context(), accountID)
	if err != nil {
		return frmeter.SubKey{}, false, err
	}
	for _, sk := range subs {
		if sk.TokenHash == hash {
			return sk, true, nil
		}
	}
	return frmeter.SubKey{}, false, nil
}

// subKeyToObject renders a metering SubKey + its product name into the oracle key object.
func subKeyToObject(r *http.Request, products ProductStore, sk frmeter.SubKey) keyObject {
	var createdPtr *string
	name := ""
	created := sk.CreatedAt
	if meta, ok, _ := products.KeyMeta(r.Context(), sk.TokenHash); ok {
		name = meta.Name
		if !meta.CreatedAt.IsZero() {
			created = meta.CreatedAt
		}
	}
	if !created.IsZero() {
		createdPtr = rfc3339Ptr(created)
	}
	return keyObject{
		Hash:      sk.TokenHash,
		Name:      name,
		Label:     keyLabel(sk.TokenHash),
		Limit:     limitUSDToFloat(sk.LimitUSD),
		Usage:     sk.UsageUSD,
		Disabled:  sk.Disabled,
		CreatedAt: createdPtr,
	}
}

// keyLabel renders a masked, NON-SECRET display handle for a key from its token hash — never a
// slice of the live secret (freerouter stores no raw key). Stable across POST and GET.
func keyLabel(hash string) string {
	if len(hash) < 8 {
		return "sk-***"
	}
	return "sk-…" + hash[:8]
}

// limitToMonthlyUSD maps the oracle per-key `limit` (USD) onto a whole-USD MONTHLY budget the
// metering library enforces per key. A nil/zero/negative limit → 0 (unlimited). A positive
// fractional limit rounds UP so a sub-dollar cap still enforces (never silently becomes unlimited).
func limitToMonthlyUSD(limit *float64) int {
	if limit == nil || *limit <= 0 {
		return 0
	}
	return int(math.Ceil(*limit))
}

// limitUSDToFloat renders a whole-USD per-key limit as the nullable oracle `limit` (null = unlimited).
func limitUSDToFloat(limitUSD int) *float64 {
	if limitUSD <= 0 {
		return nil
	}
	v := float64(limitUSD)
	return &v
}

// rfc3339Ptr renders a time as a nullable RFC3339 string pointer (nil for the zero time).
func rfc3339Ptr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
