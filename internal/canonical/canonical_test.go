package canonical

import "testing"

func TestResolve(t *testing.T) {
	cases := map[string]string{
		// already-canonical author/slug → unchanged (Claude coalesces naturally across vendors)
		"anthropic/claude-opus-4-8": "anthropic/claude-opus-4-8",
		// DeepInfra serving-variant + Bedrock base → same canonical (coalesce)
		"meta-llama/Llama-3.3-70B-Instruct-Turbo": "meta-llama/llama-3.3-70b-instruct",
		"meta-llama/llama-3.3-70b":                "meta-llama/llama-3.3-70b-instruct",
		// mixed-case normalized
		"Qwen/Qwen3-32B": "qwen/qwen3-32b",
		// dated point-release folds to the base R1 endpoint
		"deepseek-ai/DeepSeek-R1-0528": "deepseek-ai/deepseek-r1",
		// unknown single-vendor model → returned unchanged (author/slug)
		"meta-llama/Meta-Llama-3.1-8B-Instruct-Turbo": "meta-llama/Meta-Llama-3.1-8B-Instruct-Turbo",
		"  spaced/model  ":                            "spaced/model",
	}
	for in, want := range cases {
		if got := Resolve(in); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
		}
	}
}
