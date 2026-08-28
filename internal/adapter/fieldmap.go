package adapter

// Data-driven translation between freerouter's OpenAI surface and a vendor's dialect.
// These are PURE functions parameterized entirely by the descriptor's OpenAICompat maps,
// so onboarding a vendor that renames or drops params is DATA (a field_map entry), not new
// code. Unit-tested in fieldmap_test.go against a synthetic descriptor.

// MapRequest transforms an outbound request body per the vendor's field-map:
//   - any key in unsupported is DROPPED (the vendor rejects or ignores it);
//   - any key present in fieldMap is RENAMED to its mapped name (value preserved);
//   - all other keys pass through unchanged.
//
// unsupported is applied first, so dropping a key wins over renaming it. Returns a new
// map; the input is not mutated. Exported for adapter authors (and the onboarding skill's
// emitted adapters) to apply their descriptor's field-map before egress.
func MapRequest(body map[string]any, fieldMap map[string]string, unsupported []string) map[string]any {
	drop := make(map[string]struct{}, len(unsupported))
	for _, k := range unsupported {
		drop[k] = struct{}{}
	}
	out := make(map[string]any, len(body))
	for k, v := range body {
		if _, dropped := drop[k]; dropped {
			continue
		}
		if renamed, ok := fieldMap[k]; ok && renamed != "" {
			out[renamed] = v
			continue
		}
		out[k] = v
	}
	return out
}

// ApplyFinishReason normalizes a vendor finish_reason to the OpenAI vocabulary
// (e.g. "end_turn" -> "stop"). An unmapped or empty reason passes through unchanged.
func ApplyFinishReason(reason string, finishReasonMap map[string]string) string {
	if mapped, ok := finishReasonMap[reason]; ok && mapped != "" {
		return mapped
	}
	return reason
}
