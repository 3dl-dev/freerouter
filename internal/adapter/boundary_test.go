package adapter

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
)

// The one boundary, asserted structurally: an adapter DECLARES list price and TALKS to a
// provider — it NEVER meters. This test walks every field of every schema/wire type the
// contract exposes and fails if any field name (or json tag) matches a metering, ledger,
// tenancy, or wallet concept. Those belong to the in-repo meter (a separate seam),
// never to the adapter. If a future edit adds `cost`/`balance`/`is_byok`/`tenant`/… to a
// type here, this test catches the boundary crossing at compile-review time.
func TestSchema_NoMeteringOrTenancyFields(t *testing.T) {
	// Whole words that mark the meter's domain — a field whose name tokenizes to any of these
	// crosses the meter boundary. Matched per-TOKEN (not substring), so legitimate names
	// like "supported_parameters" (token "parameters") or "credential_source" (token
	// "credential") are not false-positives.
	forbidden := map[string]struct{}{
		"cost": {}, "byok": {}, "balance": {}, "wallet": {}, "ledger": {},
		"tenant": {}, "account": {}, "credit": {}, "billed": {}, "billing": {},
		"spend": {}, "reserve": {}, "settle": {}, "meter": {}, "metered": {},
		"metering": {}, "debit": {},
	}
	// Token-count fields are the OpenAI usage ENVELOPE (relayed, not priced) and are
	// explicitly allowed on Usage.
	allowed := map[string]struct{}{
		"prompt_tokens": {}, "completion_tokens": {}, "total_tokens": {},
	}

	types := []any{
		ProviderDescriptor{}, Auth{}, OpenAICompat{}, DataPolicy{},
		Model{}, Architecture{}, Pricing{}, TopProvider{}, EndpointHealth{},
		Onboarding{},
		ChatRequest{}, Message{}, ChatResponse{}, Choice{}, Usage{},
		ChatChunk{}, ChunkChoice{}, Delta{},
		EmbeddingsRequest{}, EmbeddingsResponse{}, Embedding{},
	}
	for _, typ := range types {
		walkFields(t, reflect.TypeOf(typ), forbidden, allowed)
	}
}

func walkFields(t *testing.T, rt reflect.Type, forbidden, allowed map[string]struct{}) {
	t.Helper()
	if rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		jsonName := strings.Split(f.Tag.Get("json"), ",")[0]
		if _, ok := allowed[jsonName]; ok {
			continue
		}
		for _, tok := range tokenize(f.Name + "_" + jsonName) {
			if _, bad := forbidden[tok]; bad {
				t.Errorf("%s.%s (json:%q) crosses the meter boundary: token %q — that is forge's, not the adapter's",
					rt.Name(), f.Name, jsonName, tok)
			}
		}
		// Recurse into nested struct fields (and slices/pointers of structs).
		ft := f.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft.PkgPath() == rt.PkgPath() {
			walkFields(t, ft, forbidden, allowed)
		}
	}
}

// tokenize splits a Go field name and/or json tag into lowercase word tokens, breaking on
// non-alphanumerics (snake_case) and camelCase boundaries.
func tokenize(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])):
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// The adapter contract must expose no method that records or persists usage — reading a
// vendor's token counts and relaying them is fine; storing/pricing them is the meter's.
// Assert the Provider interface's method set is exactly the translation surface.
func TestProvider_MethodSurfaceIsTranslationOnly(t *testing.T) {
	want := map[string]struct{}{
		"Descriptor": {}, "Models": {}, "Chat": {}, "ChatStream": {},
	}
	it := reflect.TypeOf((*Provider)(nil)).Elem()
	if it.NumMethod() != len(want) {
		t.Fatalf("Provider has %d methods, want %d — a method was added; ensure it is not a metering seam", it.NumMethod(), len(want))
	}
	for i := 0; i < it.NumMethod(); i++ {
		name := it.Method(i).Name
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected Provider method %q — the adapter must stay a pure translator, not a meter", name)
		}
	}
}
