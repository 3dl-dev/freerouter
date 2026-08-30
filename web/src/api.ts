// freerouter web — gateway API client (freerouter-4bf foundation).
//
// STATELESS auth: the Bearer key is the only credential; it is passed on every
// request and never persisted to a server session (nor, per the foundation rule,
// to localStorage — it lives in React state for the tab's lifetime only). The
// gateway resolves the key to a tenant through the linked metering seam on each call.

export interface SessionIdentity {
  authenticated: boolean;
  account_id: string;
  parent_account_id: string;
  // is_provider is the supply-side marker read off the tenant through the metering seam.
  // The shell shows the catalog-mutating Provider (onboarding) surface only when true;
  // the server-side gate (RequireProvider) is the actual authority (freerouter-b71).
  is_provider: boolean;
}

// getSession validates a Bearer key by resolving it at the authenticated identity
// route. A non-2xx is a failed sign-in (401 = the linked resolver rejected the key).
export async function getSession(token: string): Promise<SessionIdentity> {
  const r = await fetch("/api/v1/session", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) {
    throw new Error(`sign-in failed (${r.status})`);
  }
  return (await r.json()) as SessionIdentity;
}

export interface SessionFrame {
  object: string;
  account_id: string;
  parent_account_id: string;
  seq: number;
}

export interface StreamHandlers {
  onFrame: (frame: SessionFrame) => void;
  onDone: () => void;
  onError: (err: Error) => void;
}

// openTenantStream opens the authenticated SSE tenant-context stream and delivers
// each frame to onFrame. It uses fetch + a body reader rather than EventSource,
// because EventSource cannot attach an Authorization header. Returns an abort
// function the caller invokes on unmount / sign-out.
export function openTenantStream(token: string, h: StreamHandlers): () => void {
  const ctrl = new AbortController();

  (async () => {
    try {
      const r = await fetch("/api/v1/session/stream", {
        headers: { Authorization: `Bearer ${token}` },
        signal: ctrl.signal,
      });
      if (!r.ok || !r.body) {
        throw new Error(`stream failed (${r.status})`);
      }
      const reader = r.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";

      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });

        // SSE events are separated by a blank line.
        let sep = buf.indexOf("\n\n");
        while (sep !== -1) {
          const event = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          for (const line of event.split("\n")) {
            if (!line.startsWith("data: ")) continue;
            const payload = line.slice("data: ".length);
            if (payload === "[DONE]") {
              h.onDone();
              return;
            }
            try {
              h.onFrame(JSON.parse(payload) as SessionFrame);
            } catch {
              // ignore a malformed frame; the stream continues
            }
          }
          sep = buf.indexOf("\n\n");
        }
      }
      h.onDone();
    } catch (err) {
      if ((err as Error).name !== "AbortError") {
        h.onError(err as Error);
      }
    }
  })();

  return () => ctrl.abort();
}

// ─── Chat playground + live usage feed (freerouter-1e4) ───────────────────────
//
// The playground calls the gateway's OpenAI-compatible /chat/completions with
// streaming and reuses the same fetch+body-reader SSE plumbing as the tenant stream
// (EventSource can't send Authorization). The usage view then READS the linked
// ledger through two gateway endpoints — GET /credits and GET /generation?id= — which
// are pure seam reads: freerouter stores no usage or balance of its own.

export interface ChatMessage {
  role: "system" | "user" | "assistant";
  content: string;
}

// MeteredUsage is the gateway's final usage envelope: standard token counts PLUS the
// linked meter's settled cost / is_byok (the moat fields). freerouter never computes
// these — they are relayed from the metering seam's settle.
export interface MeteredUsage {
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  cost: number;
  is_byok: boolean;
}

export interface ChatStreamHandlers {
  // onDelta receives each incremental assistant content fragment.
  onDelta: (text: string) => void;
  // onDone fires at [DONE] with the completion id (== the generation id, the key
  // the usage view reads the request back with) and the final settled usage, when present.
  onDone: (result: { generationId: string; usage: MeteredUsage | null }) => void;
  onError: (err: Error) => void;
}

// ChatParams are the OpenAI sampling controls the playground surfaces (oracle §1.2, MIRROR):
// temperature / max_tokens / top_p. They are OPTIONAL — an absent field is omitted from the
// request so the provider default applies (never sent as 0). The gateway already types and
// threads these router→adapter→upstream (internal/core/openai.go + routing.go); the client
// only has to include them, so the moat/meter boundary is untouched.
export interface ChatParams {
  temperature?: number;
  max_tokens?: number;
  top_p?: number;
}

interface ChatChunk {
  id?: string;
  choices?: { delta?: { content?: string } }[];
  usage?: MeteredUsage | null;
}

// streamChat POSTs a streaming completion and delivers content deltas as they arrive.
// Returns an abort function. The completion id carried on every chunk is the
// generation id — captured and handed to onDone so the caller can read usage back.
export function streamChat(
  token: string,
  model: string,
  messages: ChatMessage[],
  h: ChatStreamHandlers,
  params?: ChatParams,
): () => void {
  const ctrl = new AbortController();

  (async () => {
    try {
      // Only include a param that was actually set — an omitted field lets the provider
      // default apply (empty ≠ 0). The messages array carries the FULL conversation
      // (system + prior turns + the new user turn); the gateway forwards it verbatim.
      const body: Record<string, unknown> = { model, messages, stream: true };
      if (params) {
        if (typeof params.temperature === "number") body.temperature = params.temperature;
        if (typeof params.max_tokens === "number") body.max_tokens = params.max_tokens;
        if (typeof params.top_p === "number") body.top_p = params.top_p;
      }
      const r = await fetch("/api/v1/chat/completions", {
        method: "POST",
        headers: {
          Authorization: `Bearer ${token}`,
          "Content-Type": "application/json",
        },
        body: JSON.stringify(body),
        signal: ctrl.signal,
      });
      if (!r.ok || !r.body) {
        throw new Error(`chat failed (${r.status})`);
      }
      const reader = r.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";
      let generationId = "";
      let usage: MeteredUsage | null = null;

      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });

        let sep = buf.indexOf("\n\n");
        while (sep !== -1) {
          const event = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          for (const line of event.split("\n")) {
            if (!line.startsWith("data: ")) continue;
            const payload = line.slice("data: ".length);
            if (payload === "[DONE]") {
              h.onDone({ generationId, usage });
              return;
            }
            try {
              const chunk = JSON.parse(payload) as ChatChunk;
              if (chunk.id) generationId = chunk.id;
              if (chunk.usage) usage = chunk.usage;
              const delta = chunk.choices?.[0]?.delta?.content;
              if (delta) h.onDelta(delta);
            } catch {
              // ignore a malformed chunk; the stream continues
            }
          }
          sep = buf.indexOf("\n\n");
        }
      }
      h.onDone({ generationId, usage });
    } catch (err) {
      if ((err as Error).name !== "AbortError") {
        h.onError(err as Error);
      }
    }
  })();

  return () => ctrl.abort();
}

// Credits is the tenant's nested sub-wallet balance, READ from the linked ledger via
// GET /credits (oracle §1.7). total_credits is the spendable remaining balance in USD.
export interface Credits {
  total_credits: number;
  balance_micro: number;
  billing_account_id: string;
  pools?: Record<string, number>;
}

export async function getCredits(token: string): Promise<Credits> {
  const r = await fetch("/api/v1/credits", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`credits read failed (${r.status})`);
  return ((await r.json()) as { data: Credits }).data;
}

// Generation is the per-request cost/tokens for one completion, READ from the linked
// ledger via GET /generation?id= (oracle §1.6). Sourced from the metering seam's settle,
// not stored by freerouter.
export interface Generation {
  id: string;
  model: string;
  provider_name: string;
  tokens_prompt: number;
  tokens_completion: number;
  total_cost: number;
  usage: number;
  is_byok: boolean;
}

export async function getGeneration(token: string, id: string): Promise<Generation> {
  const r = await fetch(`/api/v1/generation?id=${encodeURIComponent(id)}`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`generation read failed (${r.status})`);
  return ((await r.json()) as { data: Generation }).data;
}

// UsageItem is one activity-feed row: a recent generation the tenant ran, READ from the
// linked ledger via GET /usage (oracle §2.4). Every field is sourced from the metering seam's
// recorded event — the Activity dashboard formats and SUMS these for its running-spend display, but
// freerouter derives none of the numbers and stores no activity of its own.
export interface UsageItem {
  id: string;
  model: string;
  provider_name: string;
  tokens_prompt: number;
  tokens_completion: number;
  total_cost: number;
  usage: number;
  created_at: string;
}

// getUsage lists the tenant's recent generations for the Activity dashboard (newest first).
// A pure seam-read list — freerouter stands up no usage table.
export async function getUsage(token: string, limit?: number): Promise<UsageItem[]> {
  const qs = typeof limit === "number" ? `?limit=${limit}` : "";
  const r = await fetch(`/api/v1/usage${qs}`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`usage read failed (${r.status})`);
  return ((await r.json()) as { data: UsageItem[] }).data ?? [];
}

// ModelPricing mirrors the oracle pricing object (§1.3): every value is a STRING expressing
// USD PER UNIT (per-token for prompt/completion/cache; per-request for request; etc.); "0"
// marks a free/zero-cost dimension; a dimension is present only where it applies. These are
// the operator's LIST PRICE (display metadata) the catalog reads back from GET /models —
// freerouter computes none of it (oracle §3 MOAT-DIVERGE source, contract CONTRACT-CRED-3).
export interface ModelPricing {
  prompt?: string;
  completion?: string;
  request?: string;
  image?: string;
  web_search?: string;
  input_cache_read?: string;
  input_cache_write?: string;
  internal_reasoning?: string;
}

// Model is one catalog entry from GET /models (oracle §1.3). The Catalog browse surface
// reads the FULL oracle model object (id/name/pricing/context/architecture/top_provider)
// to render the catalog cards + model-detail view; the chat playground uses just the id.
// freerouter stores NO catalog table — every field here is served from the real catalog
// built from the registered adapters' descriptors.
export interface Model {
  id: string; // author/slug (oracle §1.3) — the author prefix is the provider
  name?: string;
  canonical_slug?: string;
  description?: string;
  context_length?: number;
  pricing?: ModelPricing;
  architecture?: {
    modality?: string;
    input_modalities?: string[];
    output_modalities?: string[];
    tokenizer?: string;
  };
  top_provider?: {
    context_length?: number;
    max_completion_tokens?: number;
    is_moderated?: boolean;
  };
  supported_parameters?: string[];
}

export async function getModels(): Promise<Model[]> {
  const r = await fetch("/api/v1/models");
  if (!r.ok) throw new Error(`models read failed (${r.status})`);
  return ((await r.json()) as { data: Model[] }).data ?? [];
}

// ─── Discovery: per-model provider endpoints + provider directory (parity epic #6) ──
//
// These two READ-ONLY surfaces power the OpenRouter-parity discovery UX: the per-model
// provider-comparison table (which providers serve a model, at what price, with what MEASURED
// telemetry) and the provider directory. Both are pure routing/display + non-billing
// observability metadata — freerouter meters nothing here and stores no catalog table; the
// data is built from the registered adapters' descriptors and the in-process health store.

// PercentileStats mirrors the oracle PercentileStats (§2.2): p50/p75/p90/p99 over a measured
// latency or throughput sample set. It is MEASURED telemetry (epic #3) — a dimension with no
// samples arrives as JSON null, never a fabricated zero.
export interface PercentileStats {
  p50: number;
  p75: number;
  p90: number;
  p99: number;
}

// EndpointPricing mirrors the oracle per-endpoint pricing object: USD-per-unit strings, with
// prompt/completion always present and the rest emitted only where the adapter declared them.
export interface EndpointPricing {
  prompt: string;
  completion: string;
  request?: string;
  image?: string;
  web_search?: string;
  input_cache_read?: string;
  input_cache_write?: string;
  internal_reasoning?: string;
}

// ModelEndpoint is one provider's way of serving a model (oracle PublicEndpoint): the serving
// provider, its list price, context ceiling, and the MEASURED telemetry facets (uptime /
// latency / throughput) the comparison table shows. Telemetry pointers are null until the
// health store has samples for that endpoint (epic #3), which the UI renders as "—".
export interface ModelEndpoint {
  name: string;
  model_id: string;
  model_name: string;
  context_length: number;
  pricing: EndpointPricing;
  provider_name: string;
  tag: string;
  quantization: string | null;
  max_completion_tokens: number | null;
  max_prompt_tokens: number | null;
  supported_parameters: string[];
  supports_implicit_caching: boolean;
  uptime_last_30m: number | null;
  uptime_last_5m: number | null;
  uptime_last_1d: number | null;
  latency_last_30m: PercentileStats | null;
  throughput_last_30m: PercentileStats | null;
}

// ModelEndpointsData is the GET /models/:a/:s/endpoints envelope: the canonical model row plus
// every provider endpoint serving it.
export interface ModelEndpointsData {
  id: string;
  name: string;
  created: number;
  description: string;
  architecture?: {
    modality?: string;
    input_modalities?: string[];
    output_modalities?: string[];
    tokenizer?: string;
  };
  endpoints: ModelEndpoint[];
}

// getModelEndpoints reads the provider endpoints serving one model id (author/slug). It is the
// data behind the per-model provider-comparison page — the headline OpenRouter model-page view.
export async function getModelEndpoints(author: string, slug: string): Promise<ModelEndpointsData> {
  const r = await fetch(
    `/api/v1/models/${encodeURIComponent(author)}/${encodeURIComponent(slug)}/endpoints`,
  );
  if (!r.ok) throw new Error(`model endpoints read failed (${r.status})`);
  return ((await r.json()) as { data: ModelEndpointsData }).data;
}

// ProviderDirEntry is one row of the provider directory (oracle GET /providers item): the
// vendor's display name + slug, plus nullable policy/location metadata emitted null until the
// descriptor carries it.
export interface ProviderDirEntry {
  name: string;
  slug: string;
  privacy_policy_url: string | null;
  terms_of_service_url: string | null;
  status_page_url: string | null;
  headquarters: string | null;
  datacenters: string[] | null;
}

// getProviders lists the distinct providers across the catalog (the provider-directory surface).
export async function getProviders(): Promise<ProviderDirEntry[]> {
  const r = await fetch("/api/v1/providers");
  if (!r.ok) throw new Error(`providers read failed (${r.status})`);
  return ((await r.json()) as { data: ProviderDirEntry[] }).data ?? [];
}

// getProviderModelCounts reads the freerouter-NATIVE per-vendor model count map ({slug: count}).
// It is a SEPARATE surface from GET /providers on purpose: the oracle /providers item stays
// drop-in-parseable (no extra field), and the directory joins this map by slug. The count is
// server-computed from the endpoint index — it CANNOT be derived client-side, because a model id
// is namespaced by AUTHOR (meta-llama, amazon…), never by the serving vendor (freerouter-e36).
export async function getProviderModelCounts(): Promise<Record<string, number>> {
  const r = await fetch("/api/v1/providers/model-counts");
  if (!r.ok) throw new Error(`provider model counts read failed (${r.status})`);
  return ((await r.json()) as { data: Record<string, number> }).data ?? {};
}

// ─── Config-driven branding (freerouter-ad9) ───────────────────────────────────
//
// Branding is OPTIONAL, public DISPLAY metadata the operator sets to skin the product
// (name, logo, accent, support/docs links) WITHOUT touching code — the OSS-clean overlay
// mechanism (docs/design/hoistable-and-operated.md). The gateway serves the GENERIC default
// (name "freerouter", no logo, neutral theme) when unset, so the shipped UI is unchanged.
// It is public read-only display data — fetched unauthenticated on load, like the catalog.

export interface Branding {
  name: string;
  logo_url?: string;
  accent?: string;
  support_url?: string;
  docs_url?: string;
}

// DEFAULT_BRANDING is the client-side fallback when the branding endpoint is unreachable —
// identical to the server's generic default, so the UI degrades to "freerouter" and never a
// blank shell. The server normally fills name; this only guards a failed fetch.
export const DEFAULT_BRANDING: Branding = { name: "freerouter" };

// getBranding reads the public branding metadata. Any failure falls back to DEFAULT_BRANDING
// (the UI must render even if the endpoint is down); an empty name is defaulted too.
export async function getBranding(): Promise<Branding> {
  try {
    const r = await fetch("/api/v1/branding");
    if (!r.ok) return DEFAULT_BRANDING;
    const b = (await r.json()) as Branding;
    return { ...b, name: b.name?.trim() || DEFAULT_BRANDING.name };
  } catch {
    return DEFAULT_BRANDING;
  }
}

// ─── Self-serve onboarding: signup + TEST-funds top-up (freerouter-ecb) ────────
//
// Both hit gateway routes that delegate to the linked metering library (signup mints a
// nested tenant + key; top-up credits the sub-wallet in the linked ledger). freerouter
// stands up no tenant table and no balance column — the client just relays the calls.
// No real payment: top-up credits TEST funds only (real payment is a later milestone).

// Signup is the freshly provisioned tenant: its account id, the parent it nests
// under, and the ONE-TIME plaintext key. The key is held in React state (never
// localStorage), exactly like a pasted key — the app signs in with it immediately.
export interface Signup {
  account_id: string;
  parent_account_id: string;
  api_key: string;
}

// signup self-provisions a new nested tenant through the gateway (unauthenticated — a
// new visitor holds no key). displayName is an optional human label for the tenant.
export async function signup(displayName: string): Promise<Signup> {
  const r = await fetch("/api/v1/signup", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ display_name: displayName }),
  });
  if (!r.ok) throw new Error(`signup failed (${r.status})`);
  return ((await r.json()) as { data: Signup }).data;
}

// becomeProvider mints a FRESH provider-flagged tenant through the gateway (unauthenticated —
// open self-register, freerouter-6ff). It returns the same one-time-key shape as signup; the
// minted tenant carries the provider marker, so signing in with its key reveals the Provider
// onboarding surface (is_provider=true → RequireProvider lets it onboard). Trust is enforced
// at payout, not here. freerouter stands up no provider table — provider-ness is the
// tenant's own marker.
export async function becomeProvider(displayName: string): Promise<Signup> {
  const r = await fetch("/api/v1/providers/signup", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ display_name: displayName }),
  });
  if (!r.ok) throw new Error(`become-provider failed (${r.status})`);
  return ((await r.json()) as { data: Signup }).data;
}

// topUp credits the signed-in tenant's sub-wallet with TEST funds and returns the new
// balance in the same Credits shape GET /credits returns — the number comes from the
// linked ledger, not the client.
export async function topUp(token: string, amountUSD: number): Promise<Credits> {
  const r = await fetch("/api/v1/credits/topup", {
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ amount_usd: amountUSD }),
  });
  if (!r.ok) throw new Error(`top-up failed (${r.status})`);
  return ((await r.json()) as { data: Credits }).data;
}

// ─── Real payment IN: Polar hosted checkout (payment-payout §1, outcome 6) ──────
//
// Buy credits is a REAL wallet top-up: the app opens a Polar hosted checkout for the
// signed-in tenant and redirects the browser to it. freerouter stamps the caller's
// billing terminus as metadata.account_id server-side, so the eventual order.created
// webhook credits THIS tenant's sub-wallet through the linked ledger — the client never
// touches a balance. When Polar is unconfigured the gateway returns a clean 503, which
// the UI renders as an unavailable state rather than a raw error.

// CheckoutUnavailableError marks the degrade-clean 503 (POLAR_ACCESS_TOKEN unset) so the
// UI can distinguish "credit purchase not available" from a genuine failure.
export class CheckoutUnavailableError extends Error {
  constructor(message = "credit purchase not available") {
    super(message);
    this.name = "CheckoutUnavailableError";
  }
}

// CheckoutParams is the buy-credits request: the Polar product (the credit pack) and an
// optional email to prefill at checkout. The account to credit is NOT sent — the gateway
// resolves it from the Bearer's billing terminus, so a tenant can only top up its own wallet.
export interface CheckoutParams {
  productID: string;
  customerEmail?: string;
}

// createCheckout opens a Polar hosted checkout for the signed-in tenant and returns the
// customer-facing checkout URL the SPA redirects to. A 503 (Polar unconfigured) throws a
// CheckoutUnavailableError so the caller shows the clean unavailable state; any other
// non-2xx throws a plain error.
export async function createCheckout(token: string, p: CheckoutParams): Promise<{ checkout_url: string }> {
  const r = await fetch("/api/v1/credits/checkout", {
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ product_id: p.productID, customer_email: p.customerEmail ?? "" }),
  });
  if (r.status === 503) throw new CheckoutUnavailableError();
  if (!r.ok) throw new Error(`checkout failed (${r.status})`);
  return (await r.json()) as { checkout_url: string };
}

// ─── BYOK: bring-your-own provider keys (OpenRouter-parity epic #9) ────────────
//
// A tenant registers its OWN provider secret so its egress uses that credential
// (is_byok=true) instead of the operator's. The gateway delegates to the linked metering
// library's credential resolver — freerouter stores no credential of its own. The secret is
// WRITE-ONLY (C-19): it is sent on register and NEVER returned on any read path. The list
// endpoint reports which VENDORS are configured, by NAME only — never the secret.

// BYOKVendorStatus is one configured integration: the vendor NAME plus markers. It NEVER
// carries the secret (C-19) — the client holds no BYO secret after the register call returns.
export interface BYOKVendorStatus {
  vendor: string;
  configured: boolean;
  is_byok: boolean;
}

// listBYOK lists the vendors the signed-in tenant has a BYO key configured for (names only).
export async function listBYOK(token: string): Promise<BYOKVendorStatus[]> {
  const r = await fetch("/api/v1/byok", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`byok list failed (${r.status})`);
  return ((await r.json()) as { data: BYOKVendorStatus[] }).data ?? [];
}

// registerBYOK registers (or replaces) the signed-in tenant's provider secret for a vendor.
// The response confirms the vendor but NEVER echoes the secret (C-19).
export async function registerBYOK(token: string, vendor: string, key: string): Promise<BYOKVendorStatus> {
  const r = await fetch("/api/v1/byok", {
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ vendor, key }),
  });
  if (!r.ok) throw new Error(`byok register failed (${r.status})`);
  return ((await r.json()) as { data: BYOKVendorStatus }).data;
}

// ─── API-key management (OpenRouter-parity epic #8) ────────────────────────────
//
// A tenant creates/lists/disables/deletes multiple NAMED keys under its account (OpenRouter's
// "multiple keys, one credit pool" model). The KEY ITSELF lives in the metering library; these
// calls orchestrate through GET/POST /api/v1/keys + PATCH/DELETE /api/v1/keys/{hash}. C-19: the
// raw key is returned EXACTLY ONCE, in createKey's `key` field, and never on any read path.

// ApiKey is one key in the oracle key-object shape (read surface — never the secret). `hash` is
// the stable, non-secret id; `label` a masked handle; `usage` the settled cost on this key.
export interface ApiKey {
  hash: string;
  name: string;
  label: string;
  limit: number | null;
  usage: number;
  disabled: boolean;
  created_at: string | null;
}

// CreatedApiKey adds the one-time raw key returned only at creation (C-19).
export interface CreatedApiKey {
  data: ApiKey;
  key: string;
}

// listKeys lists every key under the signed-in tenant's account (name/usage/limit/disabled),
// never the secret.
export async function listKeys(token: string): Promise<ApiKey[]> {
  const r = await fetch("/api/v1/keys", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`keys list failed (${r.status})`);
  return ((await r.json()) as { data: ApiKey[] }).data ?? [];
}

// createKey mints a new named key. The returned `key` is the raw secret, shown ONCE — the caller
// must surface it immediately and never store it; it is never retrievable again (C-19).
export async function createKey(token: string, name: string, limit?: number): Promise<CreatedApiKey> {
  const body: { name: string; limit?: number } = { name };
  if (limit != null && limit > 0) body.limit = limit;
  const r = await fetch("/api/v1/keys", {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!r.ok) throw new Error(`create key failed (${r.status})`);
  return (await r.json()) as CreatedApiKey;
}

// updateKey renames and/or disables a key (addressed by its non-secret hash). disabled:true is a
// one-way disable — a disabled key can no longer authenticate.
export async function updateKey(
  token: string,
  hash: string,
  patch: { name?: string; disabled?: boolean },
): Promise<ApiKey> {
  const r = await fetch(`/api/v1/keys/${encodeURIComponent(hash)}`, {
    method: "PATCH",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(patch),
  });
  if (!r.ok) throw new Error(`update key failed (${r.status})`);
  return ((await r.json()) as { data: ApiKey }).data;
}

// deleteKey permanently removes a key by its non-secret hash.
export async function deleteKey(token: string, hash: string): Promise<void> {
  const r = await fetch(`/api/v1/keys/${encodeURIComponent(hash)}`, {
    method: "DELETE",
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`delete key failed (${r.status})`);
}

// ─── Account settings (OpenRouter-parity epic #8) ──────────────────────────────
//
// Per-account default provider routing prefs (applied when a chat omits its own `provider`) plus
// a privacy / data-policy default. GET/PUT /api/v1/settings. Product preferences, not metering.

// AccountSettings is the saved default provider prefs (the oracle `provider` object, opaque here)
// + the privacy data-policy default.
export interface AccountSettings {
  provider?: unknown;
  data_collection?: string;
}

// getSettings reads the signed-in tenant's saved settings (empty object when none saved).
export async function getSettings(token: string): Promise<AccountSettings> {
  const r = await fetch("/api/v1/settings", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`settings read failed (${r.status})`);
  return ((await r.json()) as { data: AccountSettings }).data ?? {};
}

// putSettings replaces the signed-in tenant's account settings. A malformed provider object is a
// 400 (validated server-side against the same parser routing uses).
export async function putSettings(token: string, s: AccountSettings): Promise<AccountSettings> {
  const r = await fetch("/api/v1/settings", {
    method: "PUT",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(s),
  });
  if (!r.ok) throw new Error(`settings save failed (${r.status})`);
  return ((await r.json()) as { data: AccountSettings }).data ?? {};
}

// ─── Presets: saved, named inference-config bundles (OpenRouter-parity #298) ─────
//
// A preset bundles a model, sampling params, a system prompt, and provider routing prefs under
// a slug a tenant manages here and references in a request (model "@preset/<slug>" or a
// top-level "preset" field — resolved server-side in request-prep, request fields winning).
// Product config, persisted in the durable ProductStore beside settings/key-names.

// Preset is the saved bundle. Params are optional (an unset param is omitted, never sent as 0);
// provider is the opaque oracle `provider` routing object.
export interface Preset {
  slug: string;
  name: string;
  model?: string;
  models?: string[];
  temperature?: number;
  max_tokens?: number;
  top_p?: number;
  frequency_penalty?: number;
  presence_penalty?: number;
  seed?: number;
  system_prompt?: string;
  provider?: unknown;
  created_at?: string;
  updated_at?: string;
}

// PresetInput is the create/update payload — the mutable fields (slug is derived from name on
// create, and is the path key on update). Omitted params leave the provider default.
export type PresetInput = Omit<Preset, "created_at" | "updated_at">;

// listPresets lists the signed-in tenant's saved presets (empty when none).
export async function listPresets(token: string): Promise<Preset[]> {
  const r = await fetch("/api/v1/presets", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`presets list failed (${r.status})`);
  return ((await r.json()) as { data: Preset[] }).data ?? [];
}

// createPreset saves a new preset (slug derived server-side from name when omitted). A duplicate
// slug is a 409; a malformed provider object is a 400.
export async function createPreset(token: string, p: PresetInput): Promise<Preset> {
  const r = await fetch("/api/v1/presets", {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(p),
  });
  if (!r.ok) throw new Error(`create preset failed (${r.status})`);
  return ((await r.json()) as { data: Preset }).data;
}

// updatePreset shallow-merges a patch onto an existing preset (addressed by slug). Fields present
// in the patch replace; absent fields are preserved.
export async function updatePreset(token: string, slug: string, patch: Partial<PresetInput>): Promise<Preset> {
  const r = await fetch(`/api/v1/presets/${encodeURIComponent(slug)}`, {
    method: "PATCH",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(patch),
  });
  if (!r.ok) throw new Error(`update preset failed (${r.status})`);
  return ((await r.json()) as { data: Preset }).data;
}

// deletePreset removes a preset by slug.
export async function deletePreset(token: string, slug: string): Promise<void> {
  const r = await fetch(`/api/v1/presets/${encodeURIComponent(slug)}`, {
    method: "DELETE",
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!r.ok) throw new Error(`delete preset failed (${r.status})`);
}

// ─── Provider payout OUT: withdraw accrued earnings (payment-payout §2, outcome 12) ──
//
// A provider withdraws its accrued sub-wallet balance to an external Polar connected
// account. The gateway runs the crash-safe Disburse→Transfer→(paid|refund) orchestration
// (RequireProvider-gated) and returns the payout RECORD — external-transfer status only,
// never a ledger figure beyond the amount moved. freerouter stands up no ledger here.

// PayoutStatus is a payout record's external-transfer lifecycle state (mirrors pay.Status).
export type PayoutStatus = "pending" | "rejected" | "debited" | "paid" | "failed";

// PayoutRecord is the orchestrator's returned record: where a single disbursement landed
// in the Disburse→Transfer sequence. It is NOT a ledger row — the money lives in the
// provider's sub-wallet; this only tracks the external transfer's status.
export interface PayoutRecord {
  id: string;
  provider_account_id: string;
  amount_micro: number;
  destination: string;
  status: PayoutStatus;
  transfer_id?: string;
}

// PayoutUnavailableError marks the degrade-clean 503 (payouts unconfigured — the real Polar
// payout credential is operator-reserved go-live) so the UI shows a clean "not available yet"
// state rather than a raw error.
export class PayoutUnavailableError extends Error {
  constructor(message = "payouts not available yet") {
    super(message);
    this.name = "PayoutUnavailableError";
  }
}

// PayoutParams is the withdraw request: an optional amount in µUSD (absent/non-positive
// withdraws the full accrued balance) and an optional destination override. The provider
// tenant is resolved from the Bearer server-side (RequireProvider), never from the body.
export interface PayoutParams {
  amountMicro?: number;
  destination?: string;
}

// requestPayout initiates a provider payout (POST /api/v1/payouts) and returns the payout
// record with its terminal status. The two money-path outcomes (402 over-balance rejected,
// 502 transfer failed) still carry a record in the body, so those are returned — not thrown —
// letting the UI render "rejected"/"failed". A 503 throws PayoutUnavailableError; other
// errors without a record throw a plain error.
export async function requestPayout(token: string, p: PayoutParams = {}): Promise<PayoutRecord> {
  const body: Record<string, unknown> = {};
  // The server takes amount_usd; convert the optional µUSD amount to USD. Absent → full balance.
  if (typeof p.amountMicro === "number" && p.amountMicro > 0) {
    body.amount_usd = p.amountMicro / 1_000_000;
  }
  if (p.destination) body.destination = p.destination;
  const r = await fetch("/api/v1/payouts", {
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify(body),
  });
  if (r.status === 503) throw new PayoutUnavailableError();
  const parsed = (await r.json().catch(() => null)) as { data?: PayoutRecord } | null;
  if (parsed && parsed.data && typeof parsed.data.status === "string") {
    // 200 (paid), 402 (rejected), and 502 (failed) all carry the terminal record — the UI
    // renders the status either way. Only a response with no record body is a hard error.
    return parsed.data;
  }
  if (!r.ok) throw new Error(`payout failed (${r.status})`);
  throw new Error("payout returned no record");
}

// ─── Provider self-serve onboarding (freerouter-df8, the 0.3 GATE) ─────────────
//
// A provider submits its vendor's OpenAI-compatible API surface; the gateway runs the
// RUNTIME onboarding service (generate a descriptor → gate it against the vendor's real
// endpoint + the production meter seam → persist it live). freerouter compiles nothing and
// the provider deploys nothing: a gated descriptor is routable with zero code action. The
// submitted secret is used only for the live probe/seam credential — never echoed back.

// ProviderSubmission is the provider's onboarding request: the untrusted API surface plus
// the secret the gate uses for the live probe. It mirrors onboardsvc.Submission.
export interface ProviderSubmission {
  docs_url: string;
  base_url: string;
  scheme: string;
  key_env?: string;
  secret?: string;
}

// OnboardResult is the gateway's onboarding outcome (onboardsvc.OnboardResponse). On success
// (ok=true, stage="live") it lists the slug + model ids that went live and echoes the live
// probe findings; on a gate rejection (ok=false) it carries the stage + the specific reason
// the provider must fix and retry.
export interface OnboardResult {
  ok: boolean;
  stage: string;
  slug?: string;
  models?: string[];
  reason?: string;
  chat_ok?: boolean;
  stream_ok?: boolean;
  relayed_usage?: boolean;
}

// onboardProvider POSTs a provider submission to the runtime onboarding endpoint. The
// endpoint is GATED to provider-flagged tenants (freerouter-b71), so the signed-in Bearer is
// sent on every request — the server resolves it to a tenant and refuses a non-provider (403)
// or missing key (401). It does NOT throw on a gate rejection — the endpoint returns a
// structured OnboardResult (201 live, 422 gate-rejected, 502 generator failure, 503 disabled),
// so the UI can show either the listed vendor or the exact rejection reason. It throws only
// when there is no JSON body.
export async function onboardProvider(token: string, sub: ProviderSubmission): Promise<OnboardResult> {
  const r = await fetch("/api/v1/providers/onboard", {
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify(sub),
  });
  const body = (await r.json()) as OnboardResult;
  if (typeof body?.ok !== "boolean") {
    throw new Error(`onboard failed (${r.status})`);
  }
  return body;
}
