// Package breadth is a TEST-ONLY home for cross-vendor proofs that span several onboarded
// adapters at once — the payoffs of the model/provider-breadth epic (OpenRouter-parity #2)
// that no single vendor package can assert on its own:
//
//   - multi-endpoint COEXISTENCE: a model served by two or more onboarded vendors registers as
//     two or more routable endpoints under ONE canonical catalog id (the breadth × routing
//     engine payoff), while GET /models still collapses to one canonical row; and
//   - ORACLE-SHAPE conformance: every onboarded vendor's normalized model object is drop-in
//     parseable against the captured OpenRouter oracle schema (id/pricing/architecture shape),
//     reusing the internal/parity harness — SHAPE parity, not id equality (the oracle
//     namespaces differently, and its captured ids are anonymized).
//
// It has no runtime code — the doc package exists only so the co-located *_test.go files have
// a base package to compile against. It imports the vendor adapters and the read-only catalog;
// it stands up no metering and asserts no tenancy.
package breadth
