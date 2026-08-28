package core

// presets.go serves freerouter's PRESETS surface (OpenRouter-parity #298): a tenant's saved,
// named bundles of inference config — model, sampling params, a system prompt, and provider
// routing prefs — that it manages in settings and references in a request. Two halves:
//
//   1. CRUD (GET/POST /api/v1/presets, GET/PATCH/DELETE /api/v1/presets/{slug}) — tenant-
//      authenticated, persisted in the durable ProductStore (products.go) beside settings +
//      key names. A preset is PRODUCT config (routing prefs + a saved prompt), NOT metering:
//      it holds no balance/usage/tenant/credential, so it stays out of the metering library.
//
//   2. APPLY (applyPreset, called from routeMetered request-prep) — when a chat references a
//      preset (model "@preset/<slug>", combined "vendor/model@preset/<slug>", or a top-level
//      "preset" field), the preset's model/params/system/provider are the BASE and the
//      request's own explicit fields OVERRIDE (shallow-merge, request wins). This is pure
//      request-prep BEFORE the reservation is sized/taken — it rewrites only req fields and
//      touches no reserve/settle/release/fallback control flow, so the six metering-correctness
//      invariants (fallback_test.go) are untouched (same discipline as the account-default
//      prefs in settings.go and the transforms lane).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/catalog"
)

// presetResponse / presetListResponse mirror the {"data": …} envelope the settings/keys
// surfaces use.
type presetResponse struct {
	Data Preset `json:"data"`
}
type presetListResponse struct {
	Data []Preset `json:"data"`
}

// presetRefMarker is the OpenRouter reference token inside a model string: everything after it
// (up to the end) is the preset slug; everything before it is the request's own explicit model.
const presetRefMarker = "@preset/"

// handleListPresets returns the caller's saved presets (sorted by slug for a stable listing).
func handleListPresets(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		list, err := products.ListPresets(r.Context(), t.AccountID())
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read presets")
			return
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Slug < list[j].Slug })
		if list == nil {
			list = []Preset{}
		}
		writeJSON(w, http.StatusOK, presetListResponse{Data: list})
	}
}

// handleCreatePreset creates a new named preset under the caller's account. The slug is taken
// from the body's `slug` (slugified) or derived from `name`; a preset whose provider prefs are
// malformed is a 400 (validated with the SAME parser routing uses), never silently stored.
func handleCreatePreset(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var p Preset
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil && err.Error() != "EOF" {
			writeAPIError(w, http.StatusBadRequest, "invalid preset body")
			return
		}
		slug := slugify(p.Slug)
		if slug == "" {
			slug = slugify(p.Name)
		}
		if slug == "" {
			writeAPIError(w, http.StatusBadRequest, "preset requires a slug or a name")
			return
		}
		if status, msg := validatePreset(p); status != 0 {
			writeAPIError(w, status, msg)
			return
		}
		if existing, found, err := products.GetPreset(r.Context(), t.AccountID(), slug); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read preset")
			return
		} else if found {
			writeAPIError(w, http.StatusConflict, "a preset with slug "+existing.Slug+" already exists")
			return
		}
		now := time.Now().UTC()
		p.Slug = slug
		if p.Name == "" {
			p.Name = slug
		}
		p.CreatedAt = now
		p.UpdatedAt = now
		if err := products.PutPreset(r.Context(), t.AccountID(), p); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not save preset")
			return
		}
		writeJSON(w, http.StatusCreated, presetResponse{Data: p})
	}
}

// handleGetPreset returns one preset by slug (404 when the caller has no preset by that slug).
func handleGetPreset(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		p, found, err := products.GetPreset(r.Context(), t.AccountID(), r.PathValue("slug"))
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read preset")
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, "no such preset")
			return
		}
		writeJSON(w, http.StatusOK, presetResponse{Data: p})
	}
}

// handlePatchPreset shallow-merges the body onto an existing preset: JSON keys present in the
// body replace those fields, absent keys are preserved. The slug (path key) and created-at are
// immutable; updated-at is bumped. 404 when the preset does not exist.
func handlePatchPreset(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		slug := r.PathValue("slug")
		existing, found, err := products.GetPreset(r.Context(), t.AccountID(), slug)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read preset")
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, "no such preset")
			return
		}
		// json.Unmarshal onto the existing value overwrites only the keys the body carries,
		// leaving every absent field untouched — exactly PATCH shallow-merge semantics.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid patch body")
			return
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &existing); err != nil {
				writeAPIError(w, http.StatusBadRequest, "invalid patch body")
				return
			}
		}
		// Slug + created-at are immutable; bump updated-at.
		existing.Slug = slug
		if status, msg := validatePreset(existing); status != 0 {
			writeAPIError(w, status, msg)
			return
		}
		if existing.Name == "" {
			existing.Name = slug
		}
		existing.UpdatedAt = time.Now().UTC()
		if err := products.PutPreset(r.Context(), t.AccountID(), existing); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not save preset")
			return
		}
		writeJSON(w, http.StatusOK, presetResponse{Data: existing})
	}
}

// handleDeletePreset removes one preset by slug (404 when the caller has no preset by that slug).
func handleDeletePreset(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		slug := r.PathValue("slug")
		_, found, err := products.GetPreset(r.Context(), t.AccountID(), slug)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read preset")
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, "no such preset")
			return
		}
		if err := products.DeletePreset(r.Context(), t.AccountID(), slug); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not delete preset")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"slug": slug, "deleted": true}})
	}
}

// validatePreset checks a preset's provider prefs against the SAME parser routing uses, so a
// malformed default can never desync from the request-time wire shape. Returns (0, "") when
// valid, else an HTTP status + message.
func validatePreset(p Preset) (int, string) {
	if len(p.Provider) > 0 {
		if _, err := catalog.ParseProviderPrefs(p.Provider); err != nil {
			return http.StatusBadRequest, "malformed preset provider preferences"
		}
	}
	return 0, ""
}

// presetSlugFromModel splits a model string on the preset marker. When present it returns the
// slug (after the marker) and the request's own explicit model (before the marker, possibly
// empty for a bare "@preset/<slug>"). ok=false when the model carries no preset reference.
func presetSlugFromModel(model string) (slug, explicitModel string, ok bool) {
	i := strings.Index(model, presetRefMarker)
	if i < 0 {
		return "", "", false
	}
	explicitModel = model[:i]
	slug = model[i+len(presetRefMarker):]
	if slug == "" {
		return "", "", false
	}
	return slug, explicitModel, true
}

// presetReference resolves which preset (if any) a request references and the caller's own
// explicit model. It checks the model string first (@preset/<slug> or combined), then a
// top-level `preset` field (captured in Extra). It also strips the consumed `preset` field from
// Extra so it is not forwarded to the upstream nor counted as a required parameter.
func presetReference(req *ChatCompletionRequest) (slug string, hasRef bool) {
	if s, explicit, ok := presetSlugFromModel(req.Model); ok {
		req.Model = explicit // the explicit half (before @preset/) — request's own model wins
		return s, true
	}
	if v, ok := req.Extra["preset"]; ok {
		delete(req.Extra, "preset")
		if len(req.Extra) == 0 {
			req.Extra = nil
		}
		if s, ok := v.(string); ok && s != "" {
			return s, true
		}
	}
	return "", false
}

// applyPreset resolves a referenced preset for the caller and merges it into req as the BASE,
// with the request's own explicit fields overriding (request wins). It runs in routeMetered's
// request-prep, BEFORE the reservation — it rewrites only req fields and never touches the
// metering control flow. Returns (status, msg) != (0, "") only for a client error the caller
// should surface (referenced-but-missing preset → 404; presets not enabled → 400).
func applyPreset(ctx context.Context, products ProductStore, accountID string, req *ChatCompletionRequest) (int, string) {
	slug, hasRef := presetReference(req)
	if !hasRef {
		return 0, ""
	}
	if products == nil {
		return http.StatusBadRequest, "presets are not enabled on this gateway"
	}
	p, found, err := products.GetPreset(ctx, accountID, slug)
	if err != nil {
		return http.StatusInternalServerError, "could not read preset"
	}
	if !found {
		return http.StatusNotFound, "no such preset: " + slug
	}
	mergePresetIntoRequest(p, req)
	return 0, ""
}

// mergePresetIntoRequest folds a preset's config into req as the base, request-wins. A typed
// field the request already set (non-nil / non-empty) is left alone; otherwise the preset's
// value fills in. The system prompt is prepended as a system message only when the request
// carries no system message of its own.
func mergePresetIntoRequest(p Preset, req *ChatCompletionRequest) {
	if req.Model == "" {
		req.Model = p.Model
	}
	if len(req.Models) == 0 {
		req.Models = p.Models
	}
	if req.Temperature == nil {
		req.Temperature = p.Temperature
	}
	if req.MaxTokens == nil {
		req.MaxTokens = p.MaxTokens
	}
	if req.TopP == nil {
		req.TopP = p.TopP
	}
	if req.FrequencyPenalty == nil {
		req.FrequencyPenalty = p.FrequencyPenalty
	}
	if req.PresencePenalty == nil {
		req.PresencePenalty = p.PresencePenalty
	}
	if req.Seed == nil {
		req.Seed = p.Seed
	}
	if len(req.Provider) == 0 {
		req.Provider = p.Provider
	}
	if p.SystemPrompt != "" && !hasSystemMessage(req.Messages) {
		sys := ChatMessage{Role: "system", Content: TextContent(p.SystemPrompt)}
		req.Messages = append([]ChatMessage{sys}, req.Messages...)
	}
}

// hasSystemMessage reports whether the conversation already opens with a caller-supplied system
// message (so a preset's system prompt does not override the request's own).
func hasSystemMessage(msgs []ChatMessage) bool {
	for _, m := range msgs {
		if m.Role == "system" {
			return true
		}
	}
	return false
}

// slugify renders an account-unique, URL-safe preset slug from a name/slug input: lowercased,
// with runs of non [a-z0-9._-] collapsed to a single dash, and leading/trailing dashes trimmed.
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
