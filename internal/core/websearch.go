package core

// websearch.go implements freerouter's WEB-SEARCH request prep (parity epic #4): OpenRouter's
// `:online` model variant and the `plugins: [{id:"web"}]` web-search plugin. When enabled, a web
// search runs before the model call and the results are injected into the prompt as grounding
// context, so the model answers with fresh information.
//
// PLUGGABLE SEAM (the point of this lane): the LIVE search backend (Exa / a native provider /
// an operator's own index) is a later/reserved integration. This file ships the SEAM — the
// WebSearchSeam interface plus a DEGRADE-CLEAN default that returns "not configured" — and the
// recognition + request/response shaping around it, so the API surface conforms to the oracle
// today and a real backend drops in behind the seam later WITHOUT touching the metered path.
//
// DEGRADE-CLEAN (like the other optional seams — Health, Checkout, Payouts): with NO backend
// wired (Config.WebSearch nil → the not-configured stub), an `:online`/web-plugin request does
// NOT fail and NEVER FABRICATES results — it simply proceeds as an ordinary completion (no
// grounding injected). A wired backend augments the prompt with its REAL results. freerouter
// invents no search result under any configuration.
//
// METERING BOUNDARY: applyWebSearch runs in routeMetered as REQUEST PREP — AFTER Resolve, BEFORE
// the reservation is sized/taken. It only rewrites req.Messages (prepending a grounding message
// when a backend returns results); it touches no reservation, settle, release, or fallback
// control flow. The reservation is sized off the augmented request and the augmented prompt is
// metered normally at egress — the six metering invariants are untouched.
//
// Wire shape mirrors the oracle WebSearchPlugin (test/oracle/openrouter/openapi.json): {id:"web",
// enabled?, max_results?, engine?, search_prompt?, include_domains?/exclude_domains?, …}. The
// plugin config is oracle-shape-checked in the parity harness.

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrWebSearchNotConfigured is returned by the default (stub) seam when an `:online`/web-plugin
// request arrives but no live search backend is wired. It is the DEGRADE-CLEAN signal: the
// caller proceeds with an un-augmented completion rather than failing or fabricating results.
var ErrWebSearchNotConfigured = errors.New("web search not configured")

// WebSearchQuery is the parsed intent of a web-search-enabled request: the text to search for
// (derived from the latest user turn, or the plugin's explicit search_prompt) plus the caps the
// client requested. It is the SEAM INPUT — vendor-neutral, carrying no freerouter internals.
type WebSearchQuery struct {
	// Query is the search string: the plugin's search_prompt if set, else the latest user
	// message's text.
	Query string
	// MaxResults is the requested result cap (oracle WebSearchPlugin.max_results); 0 = seam default.
	MaxResults int
	// IncludeDomains / ExcludeDomains mirror the oracle plugin's domain filters (may be empty).
	IncludeDomains []string
	ExcludeDomains []string
}

// WebSearchResult is one search hit the seam returns. Title/URL/Snippet are the minimal fields
// needed to ground a completion and to cite sources; a real backend fills them from live search.
type WebSearchResult struct {
	Title   string
	URL     string
	Snippet string
}

// WebSearchResults is a seam response: the hits for one query. An empty slice is legal (a backend
// that found nothing) and, like the not-configured stub, injects no grounding — never fabricated.
type WebSearchResults struct {
	Results []WebSearchResult
}

// WebSearchSeam is the PLUGGABLE web-search backend. One implementation talks to a real search
// provider; the shipped default (notConfiguredWebSearch) returns ErrWebSearchNotConfigured. It
// is a pure query→results translator: it meters nothing, resolves no tenant, and stores nothing.
type WebSearchSeam interface {
	// Search runs one web search for the query and returns its results, or an error. Returning
	// ErrWebSearchNotConfigured signals the degrade-clean path (proceed without grounding).
	Search(ctx context.Context, q WebSearchQuery) (WebSearchResults, error)
}

// notConfiguredWebSearch is the default seam: no backend, so every search cleanly reports
// not-configured. It never returns fabricated results.
type notConfiguredWebSearch struct{}

func (notConfiguredWebSearch) Search(context.Context, WebSearchQuery) (WebSearchResults, error) {
	return WebSearchResults{}, ErrWebSearchNotConfigured
}

// webSearchSeam returns the configured backend, or the degrade-clean stub when none is wired.
func (cfg *Config) webSearchSeam() WebSearchSeam {
	if cfg.WebSearch != nil {
		return cfg.WebSearch
	}
	return notConfiguredWebSearch{}
}

// webSearchRequested reports whether the request enables web search, via EITHER the `:online`
// model-id variant OR a `plugins:[{id:"web"}]` entry (enabled != false). The web plugin config,
// when present, is returned so its caps (max_results / domains / search_prompt) shape the query.
func webSearchRequested(req ChatCompletionRequest) (plugin map[string]any, ok bool) {
	// `:online` variant on the model id (composes with other variants, e.g. "author/m:online").
	if modelHasOnlineVariant(req.Model) {
		ok = true
	}
	for _, p := range pluginEntries(req) {
		if id, _ := p["id"].(string); id == "web" {
			if en, has := p["enabled"].(bool); has && !en {
				continue // explicitly disabled
			}
			return p, true
		}
	}
	return nil, ok
}

// modelHasOnlineVariant reports whether a model id carries the ":online" variant suffix. Model
// ids are "author/slug" (no colon in the base), so any ":online" tail segment is the variant.
func modelHasOnlineVariant(model string) bool {
	for _, seg := range strings.Split(model, ":")[1:] {
		if seg == "online" {
			return true
		}
	}
	return false
}

// applyWebSearch is the request-prep entry point. When web search is requested it runs the seam
// and, on real results, PREPENDS a grounding system message so the model answers with them. On
// the not-configured stub (or any seam error, or zero results) it returns the request UNCHANGED —
// degrade-clean, never fabricating a result. Pure request prep: no metering touched.
func applyWebSearch(ctx context.Context, cfg *Config, req ChatCompletionRequest) ChatCompletionRequest {
	plugin, ok := webSearchRequested(req)
	if !ok {
		return req
	}
	q := buildWebSearchQuery(req, plugin)
	res, err := cfg.webSearchSeam().Search(ctx, q)
	if err != nil || len(res.Results) == 0 {
		// Degrade-clean: not configured / backend error / nothing found → no grounding, no
		// fabrication. The completion proceeds on the original messages.
		return req
	}
	grounding := ChatMessage{Role: "system", Content: TextContent(renderWebSearchContext(res))}
	// Prepend so the grounding frames the conversation (ahead of the user turns). A fresh slice
	// is built — the caller's Messages is never mutated.
	augmented := make([]ChatMessage, 0, len(req.Messages)+1)
	augmented = append(augmented, grounding)
	augmented = append(augmented, req.Messages...)
	req.Messages = augmented
	return req
}

// buildWebSearchQuery derives the seam input from the request and (optional) web-plugin config:
// the query is the plugin's search_prompt if set, else the latest user message's text; the caps
// come from the plugin's max_results / include_domains / exclude_domains (oracle WebSearchPlugin).
func buildWebSearchQuery(req ChatCompletionRequest, plugin map[string]any) WebSearchQuery {
	q := WebSearchQuery{}
	if plugin != nil {
		if sp, _ := plugin["search_prompt"].(string); sp != "" {
			q.Query = sp
		}
		if mr, ok := plugin["max_results"].(float64); ok {
			q.MaxResults = int(mr)
		}
		q.IncludeDomains = stringSlice(plugin["include_domains"])
		q.ExcludeDomains = stringSlice(plugin["exclude_domains"])
	}
	if q.Query == "" {
		q.Query = latestUserText(req.Messages)
	}
	return q
}

// latestUserText returns the text of the last user message (scalar or multipart), for the query.
func latestUserText(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return messageText(msgs[i])
		}
	}
	return ""
}

// renderWebSearchContext formats real seam results as a grounding system message. It labels the
// block plainly (so the model — and a human reading the transcript — knows these are retrieved
// web results) and lists each hit's title/url/snippet. It renders ONLY what the seam returned;
// it invents nothing.
func renderWebSearchContext(res WebSearchResults) string {
	var b strings.Builder
	b.WriteString("Web search results (use these to answer; cite the source URLs):\n")
	for i, r := range res.Results {
		fmt.Fprintf(&b, "%d. %s\n%s\n%s\n", i+1, r.Title, r.URL, r.Snippet)
	}
	return b.String()
}

// stringSlice coerces a decoded JSON value into a []string (from an []any of strings), or nil.
func stringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
