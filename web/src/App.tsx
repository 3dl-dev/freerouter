import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  becomeProvider,
  createCheckout,
  createKey,
  createPreset,
  CheckoutUnavailableError,
  DEFAULT_BRANDING,
  deleteKey,
  deletePreset,
  getBranding,
  getCredits,
  getGeneration,
  getModelEndpoints,
  getModels,
  getProviders,
  getProviderModelCounts,
  getSession,
  getSettings,
  getUsage,
  listBYOK,
  listKeys,
  listPresets,
  onboardProvider,
  putSettings,
  registerBYOK,
  updateKey,
  updatePreset,
  PayoutUnavailableError,
  requestPayout,
  signup,
  streamChat,
  topUp,
  type AccountSettings,
  type ApiKey,
  type Branding,
  type BYOKVendorStatus,
  type ChatMessage,
  type ChatParams,
  type Credits,
  type Generation,
  type MeteredUsage,
  type Model,
  type ModelEndpoint,
  type ModelPricing,
  type OnboardResult,
  type Preset,
  type PresetInput,
  type ProviderDirEntry,
  type PayoutRecord,
  type SessionIdentity,
  type UsageItem,
} from "./api.ts";
import { useLocationPath } from "./router.ts";

// ─── Buy-credits checkout round-trip carry (payment-payout §1, outcome 6) ───────
//
// Buying credits redirects the WHOLE tab to Polar's hosted checkout and returns to the
// app via the success_url. The foundation invariant keeps the Bearer in React state (never
// a durable localStorage session), but a full-page redirect would drop it — so for the
// duration of THIS round trip only, the token + the pre-checkout balance are stashed in
// sessionStorage (per-tab, cleared the instant we return). It is a bounded carry for the
// redirect, not a persisted server session; nothing survives the tab closing.
const CHECKOUT_TOKEN_KEY = "fr.checkout.token";
const CHECKOUT_PREBALANCE_KEY = "fr.checkout.preBalanceMicro";
// CHECKOUT_PRODUCT is the credit pack the "Buy credits" action purchases. The gateway maps
// the product to an amount; the client sends only the product id (never a balance).
const CHECKOUT_PRODUCT = "credits_5";
// CHECKOUT_RETURN_URL is the success_url the app returns to after checkout. The marker lets
// the app resume into the "payment processing…" poll on load.
const CHECKOUT_RETURN_MARKER = "checkout";

// ssGet / ssSet / ssDel are try/catch-guarded sessionStorage helpers — a private window or
// a storage-blocked context must never throw the app down; the flow degrades to a manual
// balance refresh when storage is unavailable.
function ssGet(key: string): string | null {
  try {
    return sessionStorage.getItem(key);
  } catch {
    return null;
  }
}
function ssSet(key: string, value: string): void {
  try {
    sessionStorage.setItem(key, value);
  } catch {
    /* storage unavailable; the redirect still works, the return just can't auto-restore */
  }
}
function ssDel(key: string): void {
  try {
    sessionStorage.removeItem(key);
  } catch {
    /* ignore */
  }
}

// ─── Durable sign-in (fixes "logged out on every reload") ───────────────────────
//
// The FOUNDATION shell held the Bearer in React state ONLY, so any reload/tab-close
// signed the user out — and because keys are stored hash-only with no recovery path,
// a reload before the user copied their key locked them out of the account forever.
// We now persist the key to localStorage, guarded (a private window / storage-blocked
// context must never throw the app down). This is a CLIENT convenience only: the SERVER
// stays fully stateless — the key is still re-resolved to a tenant on every request; no
// server session, no cookie, no key table. The durable-server invariant is untouched.
const AUTH_TOKEN_KEY = "fr.auth.token";
function lsGet(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}
function lsSet(key: string, value: string): void {
  try {
    localStorage.setItem(key, value);
  } catch {
    /* storage unavailable; sign-in still works for the tab's lifetime, just not across reloads */
  }
}
function lsDel(key: string): void {
  try {
    localStorage.removeItem(key);
  } catch {
    /* ignore */
  }
}

// The freerouter web shell is a STATIC, STATELESS SPA. There is no SERVER-side session:
// the Bearer key is the only credential and is re-resolved to a tenant on every request
// (no server session, cookie, or key table). For convenience the key is persisted
// client-side in localStorage (see the durable-sign-in note above) so a reload does not
// sign the user out — a purely client concern that leaves the stateless-server invariant
// intact. This is the FOUNDATION
// shell (freerouter-4bf): design-system baseline, marketplace nav skeleton mirroring
// the OpenRouter oracle IA (Catalog / Chat / Usage / Keys), stateless tenant sign-in
// against the linked meter, and live tenant-context streaming plumbing. The Web lane
// (freerouter-1e4) fills the catalog / chat / usage / keys surfaces.

type GatewayStatus = "checking" | "ok" | "unreachable";

const NAV = ["Catalog", "Chat", "Usage", "Provider", "Keys", "Settings"] as const;
type NavItem = (typeof NAV)[number];

// ── URL ↔ view vocabulary ─────────────────────────────────────────────────────────────
// Each distinct view maps to a path segment so it is a shareable, Back-button-walkable URL
// (freerouter-837). The segment is just the lowercased NAV label; the Overview is the root
// "/". Catalog's discovery sub-view is a second segment (/catalog, /catalog/providers,
// /catalog/rankings). The generic History-API sync lives in router.ts; the mapping lives
// here with the nav it describes.
function tabToPath(tab: NavItem | null): string {
  return tab === null ? "/" : "/" + tab.toLowerCase();
}
function pathToTab(path: string): NavItem | null {
  const seg = path.split("/")[1]?.toLowerCase() ?? "";
  return NAV.find((item) => item.toLowerCase() === seg) ?? null;
}

const DISCOVERY_SUBS = ["models", "providers", "rankings"] as const;
type DiscoverySub = (typeof DISCOVERY_SUBS)[number];
function subToPath(sub: DiscoverySub): string {
  // "models" is the Catalog default, so it lives at the bare /catalog (no second segment).
  return sub === "models" ? "/catalog" : "/catalog/" + sub;
}
function pathToSub(path: string): DiscoverySub {
  const seg = path.split("/")[2]?.toLowerCase() ?? "";
  return (DISCOVERY_SUBS as readonly string[]).includes(seg) ? (seg as DiscoverySub) : "models";
}

function useGatewayHealth(): GatewayStatus {
  const [status, setStatus] = useState<GatewayStatus>("checking");
  useEffect(() => {
    let live = true;
    fetch("/health")
      .then((r) => (r.ok ? "ok" : "unreachable"))
      .catch(() => "unreachable" as const)
      .then((s) => {
        if (live) setStatus(s as GatewayStatus);
      });
    return () => {
      live = false;
    };
  }, []);
  return status;
}

// useBranding fetches the config-driven branding metadata once on load and APPLIES the
// display-level effects an operator skins with (freerouter-ad9): the document title and the
// accent color (the --fr-accent stylesheet variable). The GENERIC default ("freerouter", no
// accent) leaves the UI identical to today — the accent variable is only overridden when the
// operator set one, so an unbranded gateway renders exactly as it did before this surface
// existed. Name/logo/links are consumed where they render (the header). Public, unauthenticated.
function useBranding(): Branding {
  const [branding, setBranding] = useState<Branding>(DEFAULT_BRANDING);
  useEffect(() => {
    let live = true;
    getBranding()
      .then((b) => {
        if (live) setBranding(b);
      })
      .catch(() => {
        /* getBranding already falls back to the default; nothing to do */
      });
    return () => {
      live = false;
    };
  }, []);

  // Apply the two document-level effects. Both are guarded so the default is a no-op: the
  // title is always set (to "freerouter" by default, unchanged), and the accent variable is
  // only overridden when a non-empty accent is configured.
  useEffect(() => {
    document.title = branding.name;
  }, [branding.name]);
  useEffect(() => {
    const root = document.documentElement;
    if (branding.accent && branding.accent.trim() !== "") {
      root.style.setProperty("--fr-accent", branding.accent);
    } else {
      root.style.removeProperty("--fr-accent");
    }
  }, [branding.accent]);

  return branding;
}

export function App() {
  const health = useGatewayHealth();
  const branding = useBranding();
  // The URL is the single source of truth for which view shows; path drives the shell and
  // the auth screen, navigate() is how a click or a checkout return changes it (freerouter-837).
  const [path, navigate] = useLocationPath();
  const [identity, setIdentity] = useState<SessionIdentity | null>(null);
  const tokenRef = useRef<string | null>(null);
  // checkoutReturn is set once, on load, when the app is re-entered via the Polar
  // success_url (?checkout=return). It routes the shell straight to the Usage tab in
  // "payment processing…" mode so the wallet reflects the just-bought credits.
  const [checkoutReturn, setCheckoutReturn] = useState(false);

  // restoring gates the sign-in screen while a persisted key is being re-validated on
  // load, so a returning user does not flash the "Create account" form before their
  // durable session comes back.
  const [restoring, setRestoring] = useState<boolean>(() => lsGet(AUTH_TOKEN_KEY) !== null);

  const onSignIn = useCallback((token: string, id: SessionIdentity) => {
    tokenRef.current = token;
    lsSet(AUTH_TOKEN_KEY, token);
    setIdentity(id);
  }, []);

  const onSignOut = useCallback(() => {
    tokenRef.current = null;
    lsDel(AUTH_TOKEN_KEY);
    setIdentity(null);
  }, []);

  // On load, restore a durable sign-in: if a key was persisted, re-resolve it through
  // the stateless resolver (getSession) exactly like a pasted key. A still-valid key
  // signs the user straight back in; a rejected/expired key is dropped. The server keeps
  // no session — this only spares the user re-pasting a key they already own.
  useEffect(() => {
    const saved = lsGet(AUTH_TOKEN_KEY);
    if (saved === null) return;
    let live = true;
    getSession(saved)
      .then((id) => {
        if (!live) return;
        tokenRef.current = saved;
        setIdentity(id);
      })
      .catch(() => {
        if (live) lsDel(AUTH_TOKEN_KEY);
      })
      .finally(() => {
        if (live) setRestoring(false);
      });
    return () => {
      live = false;
    };
  }, []);

  // On load, detect a return from the Polar hosted checkout. The token was stashed for the
  // redirect round trip (see the carry note above); restore the session with it so the app
  // can poll the wallet, then scrub the marker from the URL (a refresh must not re-trigger).
  useEffect(() => {
    let params: URLSearchParams;
    try {
      params = new URLSearchParams(window.location.search);
    } catch {
      return;
    }
    if (params.get(CHECKOUT_RETURN_MARKER) !== "return") return;

    setCheckoutReturn(true);
    const carried = ssGet(CHECKOUT_TOKEN_KEY);
    ssDel(CHECKOUT_TOKEN_KEY);
    // Land on /usage (in "payment processing…" mode) and scrub the ?checkout=return query in
    // one replace — no history entry, so Back doesn't bounce into the checkout round trip.
    navigate("/usage", { replace: true });
    if (carried && tokenRef.current === null) {
      // Re-resolve the carried key through the stateless resolver, exactly like a pasted key.
      getSession(carried)
        .then((id) => onSignIn(carried, id))
        .catch(() => {
          /* the carried key no longer resolves; the user simply signs back in */
        });
    }
  }, [onSignIn, navigate]);

  return (
    <div className="fr-app">
      <header className="fr-topbar">
        <button className="fr-brand" onClick={onSignOut} title={branding.name} data-testid="fr-brand">
          {branding.logo_url ? (
            <img
              src={branding.logo_url}
              alt={branding.name}
              data-testid="fr-brand-logo"
              style={{ height: "1.4rem", width: "auto", display: "block" }}
            />
          ) : (
            branding.name
          )}
        </button>
        {branding.docs_url && (
          <a
            className="fr-badge"
            href={branding.docs_url}
            target="_blank"
            rel="noreferrer"
            data-testid="fr-brand-docs"
          >
            Docs
          </a>
        )}
        {branding.support_url && (
          <a
            className="fr-badge"
            href={branding.support_url}
            target="_blank"
            rel="noreferrer"
            data-testid="fr-brand-support"
          >
            Support
          </a>
        )}
        <span className="fr-spacer" />
        <span className="fr-badge" data-testid="gateway-health">
          <span
            className={
              "fr-dot " + (health === "ok" ? "fr-dot-ok" : health === "unreachable" ? "fr-dot-bad" : "")
            }
          />
          gateway {health}
        </span>
        {identity && (
          <>
            <span className="fr-badge" data-testid="tenant-badge">
              tenant {identity.account_id}
            </span>
            <button className="fr-btn fr-btn-ghost" onClick={onSignOut}>
              Sign out
            </button>
          </>
        )}
      </header>

      {identity === null ? (
        restoring ? (
          <div className="fr-hero" data-testid="restoring-session">
            <p className="fr-dim">Restoring your session…</p>
          </div>
        ) : (
          <SignIn onSignIn={onSignIn} path={path} navigate={navigate} />
        )
      ) : (
        <AuthenticatedShell
          identity={identity}
          token={tokenRef.current ?? ""}
          onSignIn={onSignIn}
          checkoutReturn={checkoutReturn}
          path={path}
          navigate={navigate}
        />
      )}
    </div>
  );
}

type AuthMode = "signin" | "signup" | "provider";

// The signed-out screen's three tabs are shareable URLs too (freerouter-837). Any other path
// — the root, or a deep authed link like /chat opened before signing in — defaults to signin,
// so the deep link is preserved through the login and honored once the shell mounts.
function modeToPath(mode: AuthMode): string {
  return mode === "signup" ? "/signup" : mode === "provider" ? "/become-provider" : "/signin";
}
function pathToMode(path: string): AuthMode {
  const seg = path.split("/")[1]?.toLowerCase() ?? "";
  if (seg === "signup") return "signup";
  if (seg === "become-provider") return "provider";
  return "signin";
}

function SignIn({
  onSignIn,
  path,
  navigate,
}: {
  onSignIn: (token: string, id: SessionIdentity) => void;
  path: string;
  navigate: (path: string, opts?: { replace?: boolean }) => void;
}) {
  const mode = pathToMode(path);
  const setMode = (m: AuthMode) => navigate(modeToPath(m));

  return (
    <>
      <div className="fr-hero">
        <span className="fr-eyebrow">Self-hostable inference marketplace</span>
        <h1>
          One wallet for <span className="fr-hl">every provider</span>.
        </h1>
        <p>
          Call every provider through one OpenAI-compatible endpoint, hosted by you. No
          platform cut sits between your users and the model.
        </p>
        <div className="fr-hero-stats">
          <span>
            <b>Any OpenAI SDK</b> works unchanged
          </span>
          <span>
            <b>Resell</b> through nested accounts
          </span>
          <span>
            <b>Your keys</b>, or the host's
          </span>
        </div>
      </div>
      <section
        className="fr-card"
        data-testid="auth-placeholder"
        style={{ maxWidth: 460, margin: "1.5rem auto 3rem" }}
      >
      <nav className="fr-nav" style={{ marginBottom: "0.5rem", width: "100%" }}>
        <button
          className="fr-tab"
          aria-current={mode === "signin" ? "page" : undefined}
          onClick={() => setMode("signin")}
          data-testid="tab-signin"
        >
          Sign in
        </button>
        <button
          className="fr-tab"
          aria-current={mode === "signup" ? "page" : undefined}
          onClick={() => setMode("signup")}
          data-testid="tab-signup"
        >
          Create account
        </button>
        <button
          className="fr-tab"
          aria-current={mode === "provider" ? "page" : undefined}
          onClick={() => setMode("provider")}
          data-testid="tab-become-provider"
        >
          Become a provider
        </button>
      </nav>
      {mode === "signin" && <SignInForm onSignIn={onSignIn} />}
      {mode === "signup" && <SignUpForm onSignIn={onSignIn} />}
      {mode === "provider" && <BecomeProviderForm onSignIn={onSignIn} />}
      </section>
    </>
  );
}

// BecomeProviderForm is the supply-side self-register entry (freerouter-6ff, two-sided-supply
// §4.2 step 1): a participant BECOMES a provider — OPEN self-register, no operator approval —
// and the gateway mints a FRESH provider-flagged tenant + key (POST
// /api/v1/providers/signup) through the metering seam. The visitor lands signed in as that
// provider tenant, so is_provider is true and the Provider onboarding tab appears. Trust is
// enforced at payout, not here. freerouter holds no provider table — the marker is the
// tenant's own, held behind the metering seam.
function BecomeProviderForm({ onSignIn }: { onSignIn: (token: string, id: SessionIdentity) => void }) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = useCallback(async () => {
    setBusy(true);
    setError(null);
    try {
      // Mint a fresh provider-flagged tenant + key through the linked meter…
      const s = await becomeProvider(name.trim());
      // …then sign in with it, so the provider marker round-trips through the stateless
      // resolver and the shell reveals the Provider onboarding surface.
      const id = await getSession(s.api_key);
      onSignIn(s.api_key, id);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [name, onSignIn]);

  return (
    <>
      <h2 className="fr-h2">Become a provider</h2>
      <p className="fr-dim">
        List your own inference for sale. Anyone can sign up as a provider; we check you out
        when it's time to pay you, not before. You land signed in and can connect your vendor
        from the Provider tab.
      </p>
      <div className="fr-row" style={{ marginTop: "1rem" }}>
        <input
          className="fr-input"
          type="text"
          placeholder="provider name (optional)"
          value={name}
          onChange={(e) => setName(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void submit();
          }}
          data-testid="become-provider-name"
        />
        <button
          className="fr-btn"
          onClick={() => void submit()}
          disabled={busy}
          data-testid="become-provider-submit"
        >
          {busy ? "…" : "Become a provider"}
        </button>
      </div>
      {error && (
        <p className="fr-error" data-testid="become-provider-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}
    </>
  );
}

function SignInForm({ onSignIn }: { onSignIn: (token: string, id: SessionIdentity) => void }) {
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = useCallback(async () => {
    const token = key.trim();
    if (!token) return;
    setBusy(true);
    setError(null);
    try {
      const id = await getSession(token);
      onSignIn(token, id);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [key, onSignIn]);

  return (
    <>
      <h2 className="fr-h2">Sign in</h2>
      <p className="fr-dim">
        Paste your API key to sign in. No password, no stored session: the key
        identifies you on each request, and nothing is kept here.
      </p>
      <div className="fr-row" style={{ marginTop: "1rem" }}>
        <input
          className="fr-input"
          type="password"
          placeholder="fr-sk-…"
          value={key}
          onChange={(e) => setKey(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void submit();
          }}
          data-testid="key-input"
        />
        <button className="fr-btn" onClick={() => void submit()} disabled={busy || key.trim() === ""}>
          {busy ? "…" : "Continue"}
        </button>
      </div>
      {error && (
        <p className="fr-error" data-testid="signin-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}
    </>
  );
}

// SignUpForm is the self-serve onboarding path (oracle §2.6 / §1.7 provisioning): a new
// visitor names a tenant, and the gateway provisions a NESTED tenant + mints a key
// through the metering seam (freerouter stands up no tenant). The key is minted and stored
// ONLY as a hash server-side, so it is shown to the human exactly once, here. Earlier this
// screen auto-signed-in the instant the key came back, which unmounted this form and made
// the "shown once" key flash past unseen — with no recovery path, a missed key = a lost
// account. So minting now STOPS on a deliberate reveal: the visitor sees the full key with a
// copy button and must click Continue to sign in. (Continue also persists the key locally, so
// even an un-copied key survives a reload; a returning user can always mint a fresh one on the
// Keys tab.) The end-to-end proof is unchanged: Continue resolves the key through the stateless
// resolver exactly like a pasted key.
function SignUpForm({ onSignIn }: { onSignIn: (token: string, id: SessionIdentity) => void }) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // minted holds the one-time key + its resolved identity after a successful signup. Its
  // presence switches this form into the reveal step; onSignIn is deferred to Continue.
  const [minted, setMinted] = useState<{ key: string; id: SessionIdentity } | null>(null);
  const [copied, setCopied] = useState(false);

  const submit = useCallback(async () => {
    setBusy(true);
    setError(null);
    try {
      // Provision a new nested tenant + key through the linked meter, then resolve the key
      // once to prove it round-trips through the stateless resolver — but DON'T sign in yet;
      // hold on the reveal so the human can capture the one-time key first.
      const s = await signup(name.trim());
      const id = await getSession(s.api_key);
      setMinted({ key: s.api_key, id });
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [name]);

  const copyKey = useCallback(async () => {
    if (!minted) return;
    try {
      await navigator.clipboard.writeText(minted.key);
      setCopied(true);
    } catch {
      // Clipboard blocked (insecure context / permission) — the key is still visible to
      // select manually; just don't flip the copied affordance.
    }
  }, [minted]);

  // The reveal step: the key is shown in full with a copy button and a deliberate Continue.
  // This is the last time the plaintext key exists anywhere.
  if (minted) {
    return (
      <>
        <h2 className="fr-h2">Save your API key</h2>
        <p className="fr-dim">
          This is your account&apos;s key, and it is shown <strong>only once</strong> — we store
          only a hash and cannot show it again. Copy it somewhere safe before you continue.
        </p>
        <div className="fr-row" style={{ marginTop: "1rem", alignItems: "center" }}>
          <code
            data-testid="signup-key"
            style={{
              flex: 1,
              padding: "0.6rem 0.75rem",
              border: "1px solid var(--fr-border, #333)",
              borderRadius: "6px",
              wordBreak: "break-all",
              userSelect: "all",
            }}
          >
            {minted.key}
          </code>
          <button className="fr-btn" onClick={() => void copyKey()} data-testid="signup-copy">
            {copied ? "Copied ✓" : "Copy"}
          </button>
        </div>
        <div className="fr-row" style={{ marginTop: "1rem" }}>
          <button
            className="fr-btn"
            onClick={() => onSignIn(minted.key, minted.id)}
            data-testid="signup-continue"
          >
            I&apos;ve saved my key — continue
          </button>
        </div>
      </>
    );
  }

  return (
    <>
      <h2 className="fr-h2">Create account</h2>
      <p className="fr-dim">
        Create a nested account with its own metered wallet. You&apos;ll get an API key to save,
        then land signed in. Add test funds from the Usage tab to start calling models.
      </p>
      <div className="fr-row" style={{ marginTop: "1rem" }}>
        <input
          className="fr-input"
          type="text"
          placeholder="account name (optional)"
          value={name}
          onChange={(e) => setName(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void submit();
          }}
          data-testid="signup-name"
        />
        <button className="fr-btn" onClick={() => void submit()} disabled={busy} data-testid="signup-submit">
          {busy ? "…" : "Create"}
        </button>
      </div>
      {error && (
        <p className="fr-error" data-testid="signup-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}
    </>
  );
}

function AuthenticatedShell({
  identity,
  token,
  onSignIn,
  checkoutReturn = false,
  path,
  navigate,
}: {
  identity: SessionIdentity;
  token: string;
  onSignIn: (token: string, id: SessionIdentity) => void;
  // checkoutReturn is true when the shell mounts after a Polar checkout redirect returned
  // to the app — it lands the user on the Usage tab in "payment processing…" mode. The
  // landing itself is by URL now (the App root replaces to /usage on return), so this flag
  // only selects the "processing" sub-state, not the tab.
  checkoutReturn?: boolean;
  path: string;
  navigate: (path: string, opts?: { replace?: boolean }) => void;
}) {
  // The active tab IS the URL (freerouter-837): derive it from the path, and switch tabs by
  // navigating. A Back/Forward button walks the tabs because path re-reads on popstate.
  const tab = pathToTab(path);
  const setTab = useCallback(
    (next: NavItem | null) => navigate(tabToPath(next)),
    [navigate],
  );

  // Live usage state shared by the Chat playground and the Usage view. Both are pure
  // READS of the linked ledger (GET /generation + GET /credits) — freerouter stores
  // no usage or balance; this state just caches the last read for display across tabs.
  const [credits, setCredits] = useState<Credits | null>(null);
  const [lastGen, setLastGen] = useState<Generation | null>(null);

  // The model the Chat playground opens with. Picking a model in the Catalog sets it and
  // switches to Chat, so the browse → playground hand-off (oracle §2.2 "Try this model")
  // pre-selects the chosen model. Empty means the playground auto-selects the first catalog
  // model, preserving the default chat behavior when the user never visits the Catalog.
  const [chatModel, setChatModel] = useState("");
  const launchChatWith = useCallback((modelID: string) => {
    setChatModel(modelID);
    setTab("Chat");
  }, [setTab]);

  const refreshCredits = useCallback(async () => {
    try {
      setCredits(await getCredits(token));
    } catch {
      // a transient read failure leaves the last-known balance in place
    }
  }, [token]);

  // Record a completed chat: read its metered cost back out of the ledger by generation id,
  // then re-read the wallet balance. The numbers come FROM the metering seam, not from the client.
  const onCompletion = useCallback(
    async (generationId: string) => {
      if (generationId) {
        try {
          setLastGen(await getGeneration(token, generationId));
        } catch {
          // ignore; the usage panel shows whatever last resolved
        }
      }
      await refreshCredits();
    },
    [token, refreshCredits],
  );

  return (
    <section data-testid="authenticated-shell">
      <nav className="fr-nav">
        <button
          className="fr-tab"
          aria-current={tab === null ? "page" : undefined}
          onClick={() => setTab(null)}
        >
          Overview
        </button>
        {NAV.filter((item) => item !== "Provider" || identity.is_provider).map((item) => (
          <button
            key={item}
            className="fr-tab"
            aria-current={tab === item ? "page" : undefined}
            onClick={() => setTab(item)}
            data-testid={`tab-${item.toLowerCase()}`}
          >
            {item}
          </button>
        ))}
      </nav>

      {tab === null && (
        <Overview
          identity={identity}
          token={token}
          credits={credits}
          refreshCredits={refreshCredits}
          onNavigate={setTab}
          onSignIn={onSignIn}
        />
      )}
      {tab === "Catalog" && (
        <DiscoveryView onPickModel={launchChatWith} path={path} navigate={navigate} />
      )}
      {tab === "Chat" && (
        <ChatPlayground
          token={token}
          preselectedModel={chatModel}
          lastGen={lastGen}
          credits={credits}
          onCompletion={onCompletion}
        />
      )}
      {tab === "Usage" && (
        <UsageView
          token={token}
          credits={credits}
          lastGen={lastGen}
          refreshCredits={refreshCredits}
          checkoutReturn={checkoutReturn}
        />
      )}
      {tab === "Provider" && identity.is_provider && (
        <>
          <ProviderEarnings token={token} />
          <ProviderOnboard token={token} />
        </>
      )}
      {tab === "Keys" && <KeysView token={token} />}
      {tab === "Settings" && <SettingsView token={token} />}
    </section>
  );
}

// formatUSD renders a USD figure the ledger owns. The client never derives a cost — it
// only formats the number the metering seam settled.
function formatUSD(usd: number): string {
  return `$${usd.toFixed(6)}`;
}

// sleep is a small awaitable delay used by the post-checkout balance poll.
function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

// ─── BYOK / Integrations surface (OpenRouter-parity epic #9) ───────────────────
//
// The Keys tab lets a tenant register its OWN provider secret (bring-your-own-key) so its
// egress uses that credential (is_byok=true) instead of the operator's — pure self-host,
// zero custody. It reads the configured vendors by NAME through GET /api/v1/byok and adds a
// key through POST /api/v1/byok. The secret is WRITE-ONLY (C-19): it is submitted once and
// NEVER read back — the list shows vendor names only, never a secret. The vendor dropdown is
// derived from the live catalog (GET /models): a model id is author/slug, and the author is
// the credential vendor slug egress resolves under.
function KeysView({ token }: { token: string }) {
  const [configured, setConfigured] = useState<BYOKVendorStatus[]>([]);
  const [vendors, setVendors] = useState<string[]>([]);
  const [vendor, setVendor] = useState("");
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    try {
      setConfigured(await listBYOK(token));
    } catch (e) {
      setError((e as Error).message);
    }
  }, [token]);

  useEffect(() => {
    void refresh();
    // Derive the vendor options from the live catalog: the author prefix of a model id is
    // the credential vendor slug egress resolves a key under.
    getModels()
      .then((models) => {
        const set = new Set<string>();
        for (const m of models) set.add(providerOf(m.id));
        const list = Array.from(set).sort();
        setVendors(list);
        setVendor((v) => v || list[0] || "");
      })
      .catch(() => {
        // The catalog may be empty on a bare gateway; the tenant can still type a vendor.
      });
  }, [refresh]);

  const submit = useCallback(async () => {
    const vnd = vendor.trim();
    const secret = key.trim();
    if (!vnd || !secret) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await registerBYOK(token, vnd, secret);
      setKey(""); // never retain the secret in state after it is sent
      setNotice(`Saved a key for ${vnd}. The secret is stored by the meter and never shown again.`);
      await refresh();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token, vendor, key, refresh]);

  return (
    <div data-testid="keys-view">
      <ApiKeysManager token={token} />
      <div className="fr-card" style={{ marginTop: "1.5rem" }}>
      <h2 className="fr-h2">Integrations: bring your own key</h2>
      <p className="fr-dim">
        Add your own provider API key so requests to that provider go out on YOUR credential
        (billed to you at the provider, marked <code>is_byok</code>) instead of the operator's.
        A saved key is write-only. We store it and never show it again.
      </p>

      <div className="fr-row" style={{ marginTop: "1rem", flexWrap: "wrap" }}>
        {vendors.length > 0 ? (
          <select
            className="fr-input"
            value={vendor}
            onChange={(e) => setVendor(e.target.value)}
            data-testid="byok-vendor"
          >
            {vendors.map((v) => (
              <option key={v} value={v}>
                {v}
              </option>
            ))}
          </select>
        ) : (
          <input
            className="fr-input"
            placeholder="vendor (e.g. openai)"
            value={vendor}
            onChange={(e) => setVendor(e.target.value)}
            data-testid="byok-vendor"
          />
        )}
        <input
          className="fr-input"
          type="password"
          placeholder="provider API key"
          value={key}
          onChange={(e) => setKey(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void submit();
          }}
          data-testid="byok-key"
        />
        <button
          className="fr-btn"
          onClick={() => void submit()}
          disabled={busy || vendor.trim() === "" || key.trim() === ""}
          data-testid="byok-submit"
        >
          {busy ? "…" : "Add key"}
        </button>
      </div>

      {notice && (
        <p className="fr-dim" data-testid="byok-notice" style={{ marginTop: "0.75rem" }}>
          {notice}
        </p>
      )}
      {error && (
        <p className="fr-error" data-testid="byok-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}

      <h3 className="fr-h2" style={{ marginTop: "1.5rem", fontSize: "1.05rem" }}>
        Configured providers
      </h3>
      {configured.length === 0 ? (
        <p className="fr-dim" data-testid="byok-empty">
          No provider keys yet. Requests use the operator's credentials.
        </p>
      ) : (
        <ul data-testid="byok-configured" style={{ marginTop: "0.5rem", paddingLeft: "1.25rem" }}>
          {configured.map((c) => (
            <li key={c.vendor} data-testid={`byok-vendor-${c.vendor}`}>
              <strong>{c.vendor}</strong>: key configured (is_byok)
            </li>
          ))}
        </ul>
      )}
      </div>
    </div>
  );
}

// ─── API-key management surface (OpenRouter-parity epic #8) ────────────────────
//
// A tenant creates/lists/disables/deletes multiple NAMED keys under its account (OpenRouter's
// "multiple keys, one credit pool" model). The KEY ITSELF lives in the metering library; this UI
// orchestrates via /api/v1/keys. C-19: a freshly created key's secret is shown EXACTLY ONCE, in a
// copy-once banner — the table never shows it (only the non-secret hash, a masked label, usage,
// limit, disabled). It sits alongside the BYOK section in the Keys tab.
function ApiKeysManager({ token }: { token: string }) {
  const [keys, setKeys] = useState<ApiKey[]>([]);
  const [name, setName] = useState("");
  const [limit, setLimit] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // The one-time secret of the just-created key. Held in local state ONLY to show the copy-once
  // banner; it is never fetched again and is cleared when the banner is dismissed.
  const [freshKey, setFreshKey] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);

  const refresh = useCallback(async () => {
    try {
      setKeys(await listKeys(token));
    } catch (e) {
      setError((e as Error).message);
    }
  }, [token]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const create = useCallback(async () => {
    const nm = name.trim();
    if (!nm) return;
    setBusy(true);
    setError(null);
    setCopied(false);
    try {
      const lim = limit.trim() === "" ? undefined : Number(limit);
      if (lim != null && (!Number.isFinite(lim) || lim < 0)) {
        setError("Limit must be a non-negative number of USD.");
        return;
      }
      const created = await createKey(token, nm, lim);
      setFreshKey(created.key); // shown ONCE
      setName("");
      setLimit("");
      await refresh();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token, name, limit, refresh]);

  const disable = useCallback(
    async (hash: string) => {
      setError(null);
      try {
        await updateKey(token, hash, { disabled: true });
        await refresh();
      } catch (e) {
        setError((e as Error).message);
      }
    },
    [token, refresh],
  );

  const remove = useCallback(
    async (hash: string) => {
      setError(null);
      try {
        await deleteKey(token, hash);
        await refresh();
      } catch (e) {
        setError((e as Error).message);
      }
    },
    [token, refresh],
  );

  const copyFresh = useCallback(async () => {
    if (!freshKey) return;
    try {
      await navigator.clipboard.writeText(freshKey);
      setCopied(true);
    } catch {
      setCopied(false);
    }
  }, [freshKey]);

  return (
    <div className="fr-card" data-testid="apikeys-view">
      <h2 className="fr-h2">API keys</h2>
      <p className="fr-dim">
        Create named keys under your account. They share your credit balance; an optional per-key
        limit caps a key&apos;s monthly spend. A key&apos;s secret is shown once, at creation. Copy
        it now; it can never be retrieved again.
      </p>

      <div className="fr-row" style={{ marginTop: "1rem", flexWrap: "wrap" }}>
        <input
          className="fr-input"
          placeholder="key name (e.g. ci-bot)"
          value={name}
          onChange={(e) => setName(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void create();
          }}
          data-testid="apikey-name"
        />
        <input
          className="fr-input"
          type="number"
          min="0"
          placeholder="limit (USD/mo, optional)"
          value={limit}
          onChange={(e) => setLimit(e.target.value)}
          data-testid="apikey-limit"
          style={{ maxWidth: 200 }}
        />
        <button
          className="fr-btn"
          onClick={() => void create()}
          disabled={busy || name.trim() === ""}
          data-testid="apikey-create"
        >
          {busy ? "…" : "Create key"}
        </button>
      </div>

      {freshKey && (
        <div className="fr-card" data-testid="apikey-fresh" style={{ marginTop: "1rem", background: "var(--fr-accent-soft, rgba(0,0,0,0.04))" }}>
          <p className="fr-dim" style={{ marginBottom: "0.5rem" }}>
            Your new key. Copy it now, it will not be shown again:
          </p>
          <div className="fr-row" style={{ flexWrap: "wrap", alignItems: "center" }}>
            <code data-testid="apikey-fresh-secret" style={{ userSelect: "all", wordBreak: "break-all" }}>
              {freshKey}
            </code>
            <button className="fr-btn" onClick={() => void copyFresh()} data-testid="apikey-copy">
              {copied ? "Copied" : "Copy"}
            </button>
            <button
              className="fr-btn fr-btn-ghost"
              onClick={() => {
                setFreshKey(null);
                setCopied(false);
              }}
              data-testid="apikey-fresh-dismiss"
            >
              Done
            </button>
          </div>
        </div>
      )}

      {error && (
        <p className="fr-error" data-testid="apikey-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}

      <h3 className="fr-h2" style={{ marginTop: "1.5rem", fontSize: "1.05rem" }}>
        Your keys
      </h3>
      {keys.length === 0 ? (
        <p className="fr-dim" data-testid="apikeys-empty">
          No keys listed yet.
        </p>
      ) : (
        <table className="fr-table" data-testid="apikeys-table" style={{ marginTop: "0.5rem", width: "100%" }}>
          <thead>
            <tr>
              <th style={{ textAlign: "left" }}>Name</th>
              <th style={{ textAlign: "left" }}>Key</th>
              <th style={{ textAlign: "right" }}>Usage</th>
              <th style={{ textAlign: "right" }}>Limit</th>
              <th style={{ textAlign: "left" }}>Status</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {keys.map((k) => (
              <tr key={k.hash} data-testid={`apikey-row-${k.hash}`}>
                <td>{k.name || <span className="fr-dim">(unnamed)</span>}</td>
                <td>
                  <code>{k.label}</code>
                </td>
                <td style={{ textAlign: "right" }}>{formatUSD(k.usage)}</td>
                <td style={{ textAlign: "right" }}>{k.limit == null ? "—" : `$${k.limit}/mo`}</td>
                <td data-testid={`apikey-status-${k.hash}`}>
                  {k.disabled ? <span className="fr-dim">disabled</span> : "active"}
                </td>
                <td style={{ textAlign: "right" }}>
                  {!k.disabled && (
                    <button
                      className="fr-btn fr-btn-ghost"
                      onClick={() => void disable(k.hash)}
                      data-testid={`apikey-disable-${k.hash}`}
                    >
                      Disable
                    </button>
                  )}
                  <button
                    className="fr-btn fr-btn-ghost"
                    onClick={() => void remove(k.hash)}
                    data-testid={`apikey-delete-${k.hash}`}
                  >
                    Delete
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

// ─── Account settings surface (OpenRouter-parity epic #8) ──────────────────────
//
// A simple panel for account-level default provider preferences (applied to a chat that omits its
// own `provider` object) + a privacy / data-policy toggle. It reads/writes GET/PUT
// /api/v1/settings. The provider prefs are edited as the oracle `provider` JSON object (the same
// shape a request carries), validated server-side; the privacy toggle is a first-class control.
function SettingsView({ token }: { token: string }) {
  const [providerText, setProviderText] = useState("");
  const [dataCollection, setDataCollection] = useState("allow");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  useEffect(() => {
    getSettings(token)
      .then((s) => {
        if (s.provider != null) setProviderText(JSON.stringify(s.provider, null, 2));
        if (s.data_collection) setDataCollection(s.data_collection);
      })
      .catch((e) => setError((e as Error).message));
  }, [token]);

  const save = useCallback(async () => {
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const s: AccountSettings = { data_collection: dataCollection };
      const trimmed = providerText.trim();
      if (trimmed !== "") {
        try {
          s.provider = JSON.parse(trimmed);
        } catch {
          setError("Default provider preferences must be a valid JSON object.");
          return;
        }
      }
      await putSettings(token, s);
      setNotice("Settings saved. New chats that omit provider preferences use these defaults.");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token, providerText, dataCollection]);

  return (
    <>
    <div className="fr-card" data-testid="settings-view">
      <h2 className="fr-h2">Settings</h2>
      <p className="fr-dim">
        Account defaults applied to requests that don&apos;t specify their own. A request&apos;s own
        preferences always win.
      </p>

      <h3 className="fr-h2" style={{ marginTop: "1.25rem", fontSize: "1.05rem" }}>
        Privacy: data policy
      </h3>
      <p className="fr-dim">
        With <strong>deny</strong>, requests route only to provider endpoints that do not train on
        your prompts.
      </p>
      <div className="fr-row" style={{ marginTop: "0.5rem" }}>
        <select
          className="fr-input"
          value={dataCollection}
          onChange={(e) => setDataCollection(e.target.value)}
          data-testid="settings-data-collection"
        >
          <option value="allow">allow (default)</option>
          <option value="deny">deny (no prompt training)</option>
        </select>
      </div>

      <h3 className="fr-h2" style={{ marginTop: "1.5rem", fontSize: "1.05rem" }}>
        Default provider preferences
      </h3>
      <p className="fr-dim">
        The oracle <code>provider</code> routing object (order / only / ignore / sort / …) applied
        as your account default. Leave blank for none.
      </p>
      <textarea
        className="fr-input"
        value={providerText}
        onChange={(e) => setProviderText(e.target.value)}
        placeholder={'{\n  "sort": "price"\n}'}
        data-testid="settings-provider"
        rows={6}
        style={{ width: "100%", fontFamily: "monospace", marginTop: "0.5rem" }}
      />

      <div className="fr-row" style={{ marginTop: "1rem" }}>
        <button className="fr-btn" onClick={() => void save()} disabled={busy} data-testid="settings-save">
          {busy ? "…" : "Save settings"}
        </button>
      </div>

      {notice && (
        <p className="fr-dim" data-testid="settings-notice" style={{ marginTop: "0.75rem" }}>
          {notice}
        </p>
      )}
      {error && (
        <p className="fr-error" data-testid="settings-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}
    </div>
    <PresetsManager token={token} />
    </>
  );
}

// ─── Presets manager (OpenRouter-parity #298) ─────────────────────────────────
//
// A tenant creates/edits/deletes saved, named inference-config bundles (model + sampling params +
// system prompt + provider prefs). They persist in the durable ProductStore via /api/v1/presets
// and are referenced in a request as model "@preset/<slug>" (or a top-level "preset" field). The
// playground's "apply preset" selector loads a preset's config into the compose form.

// blankPresetForm is the empty create/edit form state.
interface PresetForm {
  slug: string; // empty on create (derived server-side from name); set when editing
  name: string;
  model: string;
  system_prompt: string;
  temperature: string;
  max_tokens: string;
  top_p: string;
  provider: string; // JSON text, optional
}
const blankPresetForm: PresetForm = {
  slug: "",
  name: "",
  model: "",
  system_prompt: "",
  temperature: "",
  max_tokens: "",
  top_p: "",
  provider: "",
};

// presetToForm loads a saved preset into the editable form.
function presetToForm(p: Preset): PresetForm {
  return {
    slug: p.slug,
    name: p.name ?? "",
    model: p.model ?? "",
    system_prompt: p.system_prompt ?? "",
    temperature: p.temperature != null ? String(p.temperature) : "",
    max_tokens: p.max_tokens != null ? String(p.max_tokens) : "",
    top_p: p.top_p != null ? String(p.top_p) : "",
    provider: p.provider != null ? JSON.stringify(p.provider, null, 2) : "",
  };
}

// formToInput builds the API payload from the form, omitting blank params (an unset param leaves
// the provider default; it is never sent as 0). Throws on a non-JSON provider object.
function formToInput(f: PresetForm): PresetInput {
  const num = (s: string): number | undefined => {
    const t = s.trim();
    if (t === "") return undefined;
    const v = Number(t);
    return Number.isFinite(v) ? v : undefined;
  };
  const input: PresetInput = { slug: f.slug, name: f.name.trim() };
  if (f.model.trim() !== "") input.model = f.model.trim();
  if (f.system_prompt.trim() !== "") input.system_prompt = f.system_prompt;
  const temp = num(f.temperature);
  if (temp != null) input.temperature = temp;
  const mt = num(f.max_tokens);
  if (mt != null) input.max_tokens = mt;
  const tp = num(f.top_p);
  if (tp != null) input.top_p = tp;
  const prov = f.provider.trim();
  if (prov !== "") input.provider = JSON.parse(prov);
  return input;
}

function PresetsManager({ token }: { token: string }) {
  const [presets, setPresets] = useState<Preset[]>([]);
  const [models, setModels] = useState<string[]>([]);
  const [form, setForm] = useState<PresetForm>(blankPresetForm);
  const [editing, setEditing] = useState<string | null>(null); // slug being edited, null = create
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    try {
      setPresets(await listPresets(token));
    } catch (e) {
      setError((e as Error).message);
    }
  }, [token]);

  useEffect(() => {
    void refresh();
    getModels()
      .then((ms) => setModels(ms.map((m) => m.id)))
      .catch(() => {
        /* catalog unavailable; the user can still type a model id */
      });
  }, [refresh]);

  const resetForm = useCallback(() => {
    setForm(blankPresetForm);
    setEditing(null);
    setError(null);
    setNotice(null);
  }, []);

  const edit = useCallback((p: Preset) => {
    setForm(presetToForm(p));
    setEditing(p.slug);
    setError(null);
    setNotice(null);
  }, []);

  const save = useCallback(async () => {
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      if (form.name.trim() === "" && form.slug.trim() === "") {
        setError("A preset needs a name.");
        return;
      }
      let input: PresetInput;
      try {
        input = formToInput(form);
      } catch {
        setError("Provider preferences must be a valid JSON object.");
        return;
      }
      let msg: string;
      if (editing) {
        await updatePreset(token, editing, input);
        msg = `Preset "${input.name || editing}" updated.`;
      } else {
        const created = await createPreset(token, input);
        msg = `Preset "${created.name}" created. Reference it as model "@preset/${created.slug}".`;
      }
      // resetForm clears the form + any prior notice/error; set the success notice AFTER it.
      resetForm();
      setNotice(msg);
      await refresh();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [form, editing, token, resetForm, refresh]);

  const remove = useCallback(
    async (slug: string) => {
      setError(null);
      setNotice(null);
      try {
        await deletePreset(token, slug);
        if (editing === slug) resetForm();
        await refresh();
      } catch (e) {
        setError((e as Error).message);
      }
    },
    [token, editing, resetForm, refresh],
  );

  return (
    <div className="fr-card" data-testid="presets-view">
      <h2 className="fr-h2">Presets</h2>
      <p className="fr-dim">
        Saved bundles of inference config: a model, sampling params, a system prompt, and provider
        preferences. Reference one in a request as <code>model: &quot;@preset/&lt;slug&gt;&quot;</code>, or
        apply it in the Chat playground.
      </p>

      {/* Saved presets list. */}
      {presets.length === 0 ? (
        <p className="fr-dim" data-testid="presets-empty" style={{ marginTop: "0.75rem" }}>
          No presets yet. Create one below.
        </p>
      ) : (
        <table className="fr-table" data-testid="presets-table" style={{ marginTop: "0.75rem", width: "100%" }}>
          <thead>
            <tr>
              <th style={{ textAlign: "left" }}>Name</th>
              <th style={{ textAlign: "left" }}>Slug</th>
              <th style={{ textAlign: "left" }}>Model</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {presets.map((p) => (
              <tr key={p.slug} data-testid={`preset-row-${p.slug}`}>
                <td>{p.name}</td>
                <td><code>{p.slug}</code></td>
                <td>{p.model || "—"}</td>
                <td style={{ textAlign: "right", whiteSpace: "nowrap" }}>
                  <button className="fr-btn fr-btn-ghost" onClick={() => edit(p)} data-testid={`preset-edit-${p.slug}`}>
                    Edit
                  </button>{" "}
                  <button className="fr-btn fr-btn-ghost" onClick={() => void remove(p.slug)} data-testid={`preset-delete-${p.slug}`}>
                    Delete
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      {/* Create / edit form. */}
      <h3 className="fr-h2" style={{ marginTop: "1.5rem", fontSize: "1.05rem" }}>
        {editing ? `Edit preset "${editing}"` : "New preset"}
      </h3>
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap", gap: "0.5rem" }}>
        <input
          className="fr-input"
          placeholder="Preset name"
          value={form.name}
          onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
          data-testid="preset-name"
          style={{ maxWidth: 220 }}
        />
        <input
          className="fr-input"
          list="fr-preset-model-list"
          placeholder="model id (optional)"
          value={form.model}
          onChange={(e) => setForm((f) => ({ ...f, model: e.target.value }))}
          data-testid="preset-model"
          style={{ maxWidth: 240 }}
        />
        <datalist id="fr-preset-model-list">
          {models.map((id) => (
            <option key={id} value={id} />
          ))}
        </datalist>
      </div>
      <textarea
        className="fr-input"
        placeholder="System prompt (optional)"
        value={form.system_prompt}
        onChange={(e) => setForm((f) => ({ ...f, system_prompt: e.target.value }))}
        rows={2}
        style={{ width: "100%", marginTop: "0.5rem", resize: "vertical" }}
        data-testid="preset-system"
      />
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap", gap: "0.5rem" }}>
        <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
          temperature
          <input
            className="fr-input"
            type="number"
            step="0.1"
            min="0"
            max="2"
            placeholder="default"
            value={form.temperature}
            onChange={(e) => setForm((f) => ({ ...f, temperature: e.target.value }))}
            style={{ maxWidth: 120 }}
            data-testid="preset-temperature"
          />
        </label>
        <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
          max_tokens
          <input
            className="fr-input"
            type="number"
            step="1"
            min="1"
            placeholder="default"
            value={form.max_tokens}
            onChange={(e) => setForm((f) => ({ ...f, max_tokens: e.target.value }))}
            style={{ maxWidth: 120 }}
            data-testid="preset-max-tokens"
          />
        </label>
        <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
          top_p
          <input
            className="fr-input"
            type="number"
            step="0.05"
            min="0"
            max="1"
            placeholder="default"
            value={form.top_p}
            onChange={(e) => setForm((f) => ({ ...f, top_p: e.target.value }))}
            style={{ maxWidth: 120 }}
            data-testid="preset-top-p"
          />
        </label>
      </div>
      <textarea
        className="fr-input"
        placeholder={'Provider preferences JSON (optional), e.g. {"sort":"price"}'}
        value={form.provider}
        onChange={(e) => setForm((f) => ({ ...f, provider: e.target.value }))}
        rows={3}
        style={{ width: "100%", marginTop: "0.5rem", fontFamily: "monospace", resize: "vertical" }}
        data-testid="preset-provider"
      />

      <div className="fr-row" style={{ marginTop: "0.75rem" }}>
        <button className="fr-btn" onClick={() => void save()} disabled={busy} data-testid="preset-save">
          {busy ? "…" : editing ? "Save changes" : "Create preset"}
        </button>
        {editing && (
          <button className="fr-btn fr-btn-ghost" onClick={resetForm} data-testid="preset-cancel">
            Cancel
          </button>
        )}
      </div>

      {notice && (
        <p className="fr-dim" data-testid="presets-notice" style={{ marginTop: "0.75rem" }}>
          {notice}
        </p>
      )}
      {error && (
        <p className="fr-error" data-testid="presets-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}
    </div>
  );
}

// ─── Catalog browse surface (freerouter-a3d, oracle §2.1/§2.2) ─────────────────
//
// The Catalog reads the REAL catalog from GET /models and renders the OpenRouter-parity
// browse grid + model-detail view. It is a READ-ONLY view of routing/display metadata —
// freerouter holds no catalog table; the list is built from the registered adapters'
// descriptors (incl. any runtime-onboarded vendor). Picking a model hands its id to the
// Chat playground. No pricing is computed here: the per-M-token figures are pure display
// conversions of the operator's LIST PRICE strings the catalog serves.

// providerOf extracts the author/provider from an author/slug model id (oracle §1.3).
function providerOf(id: string): string {
  const slash = id.indexOf("/");
  return slash > 0 ? id.slice(0, slash) : id;
}

// perMTok converts an oracle USD-per-token pricing string (§1.3) to USD per MILLION tokens,
// the unit the catalog displays (oracle §2.1). A blank/malformed/"0" dimension is 0 (free).
function perMTok(usdPerToken?: string): number {
  if (!usdPerToken) return 0;
  const v = Number(usdPerToken);
  return Number.isFinite(v) ? v * 1_000_000 : 0;
}

// formatPerMTok renders a per-M-token price. A zero dimension shows as "Free".
function formatPerMTok(usdPerToken?: string): string {
  const v = perMTok(usdPerToken);
  return v === 0 ? "Free" : `$${v.toFixed(2)}/M`;
}

// priceSummary renders a card's one-line price: "Free" when both prompt and completion are
// zero, else "<in>/M in · <out>/M out" — the same normalization the oracle catalog shows.
function priceSummary(pricing?: ModelPricing): string {
  const inP = perMTok(pricing?.prompt);
  const outP = perMTok(pricing?.completion);
  if (inP === 0 && outP === 0) return "Free";
  return `${formatPerMTok(pricing?.prompt)} in · ${formatPerMTok(pricing?.completion)} out`;
}

// modalitiesOf returns a model's input modalities (architecture.input_modalities), the facet
// the modality filter narrows on (oracle §2.1). Empty/absent falls back to the coarse
// architecture.modality string, then to ["text"] so a model always has at least one bucket.
function modalitiesOf(m: Model): string[] {
  const inputs = m.architecture?.input_modalities;
  if (inputs && inputs.length > 0) return inputs;
  if (m.architecture?.modality) {
    // A coarse "text->text" style token: take the input half before the arrow.
    const head = m.architecture.modality.split(/[-+]?>|->/)[0].trim();
    if (head) return head.split(/[+,]/).map((s) => s.trim()).filter(Boolean);
  }
  return ["text"];
}

// ctxOf is a model's effective context length (top-level, else the top_provider facet, else 0).
function ctxOf(m: Model): number {
  return m.context_length ?? m.top_provider?.context_length ?? 0;
}

// outputModalitiesOf returns a model's output modalities (architecture.output_modalities), the
// mirror of modalitiesOf. Empty/absent falls back to the coarse architecture.modality's output
// half, then ["text"] — so a model always has at least one output bucket.
function outputModalitiesOf(m: Model): string[] {
  const outs = m.architecture?.output_modalities;
  if (outs && outs.length > 0) return outs;
  if (m.architecture?.modality) {
    // "text->text" style token: take the output half after the arrow.
    const parts = m.architecture.modality.split(/->|[-+]?>/);
    const tail = (parts[parts.length - 1] ?? "").trim();
    if (tail) return tail.split(/[+,]/).map((s) => s.trim()).filter(Boolean);
  }
  return ["text"];
}

// isChatModel reports whether a model is usable at /chat/completions: text IN and text OUT.
// This excludes embeddings (text→vector), image/video generation (→image/video), text-to-speech
// (→audio), and transcription (audio→text) — all of which 502 on a chat request. The catalog
// still lists them as marketplace products; only the chat surfaces filter to these.
function isChatModel(m: Model): boolean {
  return modalitiesOf(m).includes("text") && outputModalitiesOf(m).includes("text");
}

// formatContextK renders a context length compactly for the scannable catalog rows: 128000 →
// "128K", 1000000 → "1M". The exact figure stays on the model-detail page (toLocaleString).
function formatContextK(n: number): string {
  if (n >= 1_000_000) return `${Number((n / 1_000_000).toFixed(n % 1_000_000 === 0 ? 0 : 1))}M`;
  if (n >= 1_000) return `${Math.round(n / 1_000)}K`;
  return String(n);
}

type CatalogSort = "name" | "price" | "price-desc" | "context";

function CatalogView({ onPickModel }: { onPickModel: (modelID: string) => void }) {
  const [models, setModels] = useState<Model[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [query, setQuery] = useState("");
  const [provider, setProvider] = useState("all");
  const [modality, setModality] = useState("all");
  const [maxPrice, setMaxPrice] = useState("");
  const [minContext, setMinContext] = useState("");
  const [sort, setSort] = useState<CatalogSort>("name");
  const [selected, setSelected] = useState<Model | null>(null);

  useEffect(() => {
    let live = true;
    getModels()
      .then((ms) => {
        if (live) setModels(ms);
      })
      .catch((e) => {
        if (live) setError((e as Error).message);
      });
    return () => {
      live = false;
    };
  }, []);

  // The distinct provider + modality option sets, derived from the live catalog so the dropdowns
  // only ever offer values that exist.
  const providerOptions = useMemo(() => {
    const set = new Set<string>();
    for (const m of models ?? []) set.add(providerOf(m.id));
    return Array.from(set).sort();
  }, [models]);
  const modalityOptions = useMemo(() => {
    const set = new Set<string>();
    for (const m of models ?? []) for (const mod of modalitiesOf(m)) set.add(mod);
    return Array.from(set).sort();
  }, [models]);

  // Rich filter (text + provider + modality + price ceiling + context floor) then sort — the
  // oracle catalog's filter/sort surface (§2.1), over the real catalog. Price sorts/filters use
  // the prompt list price per-M; context uses the effective context length.
  const shown = useMemo(() => {
    const all = models ?? [];
    const q = query.trim().toLowerCase();
    const maxP = maxPrice.trim() === "" ? null : Number(maxPrice);
    const minC = minContext.trim() === "" ? null : Number(minContext);
    const filtered = all.filter((m) => {
      if (q && !(
        m.id.toLowerCase().includes(q) ||
        (m.name ?? "").toLowerCase().includes(q) ||
        providerOf(m.id).toLowerCase().includes(q)
      )) return false;
      if (provider !== "all" && providerOf(m.id) !== provider) return false;
      if (modality !== "all" && !modalitiesOf(m).includes(modality)) return false;
      if (maxP != null && Number.isFinite(maxP) && perMTok(m.pricing?.prompt) > maxP) return false;
      if (minC != null && Number.isFinite(minC) && ctxOf(m) < minC) return false;
      return true;
    });
    filtered.sort((a, b) => {
      switch (sort) {
        case "price":
          return perMTok(a.pricing?.prompt) - perMTok(b.pricing?.prompt);
        case "price-desc":
          return perMTok(b.pricing?.prompt) - perMTok(a.pricing?.prompt);
        case "context":
          return ctxOf(b) - ctxOf(a);
        default:
          return (a.name ?? a.id).localeCompare(b.name ?? b.id);
      }
    });
    return filtered;
  }, [models, query, provider, modality, maxPrice, minContext, sort]);

  const resetFilters = useCallback(() => {
    setQuery("");
    setProvider("all");
    setModality("all");
    setMaxPrice("");
    setMinContext("");
    setSort("name");
  }, []);

  if (selected) {
    return (
      <ModelDetail
        model={selected}
        onBack={() => setSelected(null)}
        onLaunch={() => onPickModel(selected.id)}
      />
    );
  }

  return (
    <div className="fr-card" data-testid="catalog-view">
      <h2 className="fr-h2">Model catalog</h2>
      <p className="fr-dim">
        Every model available on this gateway, read live from the catalog (<code>GET /models</code>).
        Prices are the operator's list price, normalized to USD per million tokens; the billed
        unit is settled when the request runs. Pick a model to open its provider comparison or
        try it in the playground.
      </p>

      <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap" }}>
        <input
          className="fr-input"
          placeholder="Filter by provider, name, or id…"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          style={{ maxWidth: 320 }}
          data-testid="catalog-filter"
        />
        <select
          className="fr-input"
          value={sort}
          onChange={(e) => setSort(e.target.value as CatalogSort)}
          style={{ maxWidth: 190 }}
          data-testid="catalog-sort"
        >
          <option value="name">Sort: name</option>
          <option value="price">Sort: price (low → high)</option>
          <option value="price-desc">Sort: price (high → low)</option>
          <option value="context">Sort: context (large → small)</option>
        </select>
        <span className="fr-badge" data-testid="catalog-count">
          {shown.length} model{shown.length === 1 ? "" : "s"}
        </span>
      </div>

      {/* Rich facet filters (parity epic #6): provider · modality · price ceiling · context floor. */}
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap" }} data-testid="catalog-facets">
        <label className="fr-facet">
          provider
          <select
            className="fr-input"
            value={provider}
            onChange={(e) => setProvider(e.target.value)}
            style={{ maxWidth: 180 }}
            data-testid="catalog-filter-provider"
          >
            <option value="all">all providers</option>
            {providerOptions.map((p) => (
              <option key={p} value={p}>{p}</option>
            ))}
          </select>
        </label>
        <label className="fr-facet">
          modality
          <select
            className="fr-input"
            value={modality}
            onChange={(e) => setModality(e.target.value)}
            style={{ maxWidth: 160 }}
            data-testid="catalog-filter-modality"
          >
            <option value="all">any modality</option>
            {modalityOptions.map((mod) => (
              <option key={mod} value={mod}>{mod}</option>
            ))}
          </select>
        </label>
        <label className="fr-facet">
          max $/M in
          <input
            className="fr-input"
            type="number"
            min="0"
            step="0.5"
            placeholder="any"
            value={maxPrice}
            onChange={(e) => setMaxPrice(e.target.value)}
            style={{ maxWidth: 110 }}
            data-testid="catalog-filter-maxprice"
          />
        </label>
        <label className="fr-facet">
          min context
          <input
            className="fr-input"
            type="number"
            min="0"
            step="1000"
            placeholder="any"
            value={minContext}
            onChange={(e) => setMinContext(e.target.value)}
            style={{ maxWidth: 130 }}
            data-testid="catalog-filter-mincontext"
          />
        </label>
        <button
          className="fr-btn fr-btn-ghost"
          onClick={resetFilters}
          data-testid="catalog-filter-reset"
        >
          Reset
        </button>
      </div>

      {error && (
        <p className="fr-error" data-testid="catalog-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}

      {models === null && !error && (
        <p className="fr-dim" style={{ marginTop: "1rem" }} data-testid="catalog-loading">
          Loading catalog…
        </p>
      )}

      {models !== null && shown.length === 0 && !error && (
        <div className="fr-empty" style={{ marginTop: "1rem" }} data-testid="catalog-empty">
          No models match this filter.
        </div>
      )}

      {/* A scannable statement, not a card wall (design "Meter" P2): one row per model, aligned
          columns for provider · context · price, so the marketplace reads like an instrument
          readout. Every value is from the catalog object; picking a row opens the provider
          comparison + playground. */}
      <div className="fr-modeltable" data-testid="catalog-list">
        {shown.length > 0 && (
          <div className="fr-modeltable__head" aria-hidden="true">
            <span>Model</span>
            <span>Provider</span>
            <span className="fr-model-row__num">Context</span>
            <span className="fr-model-row__num">Price / M · in → out</span>
          </div>
        )}
        {shown.map((m) => (
          <button
            key={m.id}
            className="fr-model-row"
            data-testid="catalog-card"
            data-model={m.id}
            onClick={() => setSelected(m)}
          >
            <span className="fr-model-row__main">
              <span className="fr-model-row__name" data-testid="catalog-card-name">
                {m.name ?? m.id}
              </span>
              <code className="fr-model-row__id" data-testid="catalog-card-id">
                {m.id}
              </code>
            </span>
            <span className="fr-model-row__cell">
              <span className="fr-badge" data-testid="catalog-card-provider">
                {providerOf(m.id)}
              </span>
            </span>
            <span className="fr-model-row__cell fr-model-row__num" data-testid="catalog-card-context">
              {ctxOf(m) > 0 ? formatContextK(ctxOf(m)) : "—"}
            </span>
            <span
              className="fr-model-row__cell fr-model-row__num fr-accent-num"
              data-testid="catalog-card-price"
            >
              {priceSummary(m.pricing)}
            </span>
          </button>
        ))}
      </div>
    </div>
  );
}

// ModelDetail mirrors the oracle model-detail page (§2.2): overview/description, a provider
// row, pricing (input/output/cache), context + max output metadata, and supported params —
// with the "Try this model" action that hands the model to the Chat playground. Everything
// shown is read from the catalog's model object; nothing is metered or computed here.
function ModelDetail({
  model,
  onBack,
  onLaunch,
}: {
  model: Model;
  onBack: () => void;
  onLaunch: () => void;
}) {
  const p = model.pricing;
  const maxOut = model.top_provider?.max_completion_tokens;
  const ctx = model.context_length ?? model.top_provider?.context_length;

  return (
    <div className="fr-card" data-testid="catalog-detail" data-model={model.id}>
      <div className="fr-row" style={{ justifyContent: "space-between", flexWrap: "wrap" }}>
        <h2 className="fr-h2" data-testid="catalog-detail-name" style={{ margin: 0 }}>
          {model.name ?? model.id}
        </h2>
        <div className="fr-row">
          <button className="fr-btn fr-btn-ghost" onClick={onBack} data-testid="catalog-back">
            Back to catalog
          </button>
          {/* The playground is chat-only. Offer "Try" for chat models; for embeddings/image/
              speech models it would 502, so show what the model does instead of a dead button. */}
          {isChatModel(model) ? (
            <button className="fr-btn" onClick={onLaunch} data-testid="catalog-launch">
              Try in playground
            </button>
          ) : (
            <span className="fr-badge" data-testid="catalog-nonchat">
              {outputModalitiesOf(model)[0] ?? "non-text"} model
            </span>
          )}
        </div>
      </div>

      <code className="fr-dim" data-testid="catalog-detail-id" style={{ fontSize: "0.82rem" }}>
        {model.id}
      </code>

      {model.description && (
        <p className="fr-dim" style={{ marginTop: "0.6rem" }} data-testid="catalog-detail-description">
          {model.description}
        </p>
      )}

      <div className="fr-row" style={{ marginTop: "0.9rem", flexWrap: "wrap" }}>
        <span className="fr-badge" data-testid="catalog-detail-provider">
          provider {providerOf(model.id)}
        </span>
        {typeof ctx === "number" && ctx > 0 && (
          <span className="fr-badge" data-testid="catalog-detail-context">
            {ctx.toLocaleString()} context
          </span>
        )}
        {typeof maxOut === "number" && maxOut > 0 && (
          <span className="fr-badge" data-testid="catalog-detail-maxout">
            {maxOut.toLocaleString()} max output
          </span>
        )}
        {model.architecture?.tokenizer && (
          <span className="fr-badge">tokenizer {model.architecture.tokenizer}</span>
        )}
      </div>

      <h2 className="fr-h2" style={{ marginTop: "1.1rem" }}>
        Pricing
      </h2>
      <div className="fr-row" style={{ flexWrap: "wrap" }} data-testid="catalog-detail-pricing">
        <span className="fr-badge" data-testid="catalog-detail-price-in">
          input {formatPerMTok(p?.prompt)}
        </span>
        <span className="fr-badge" data-testid="catalog-detail-price-out">
          output {formatPerMTok(p?.completion)}
        </span>
        {p?.input_cache_read && perMTok(p.input_cache_read) > 0 && (
          <span className="fr-badge">cache read {formatPerMTok(p.input_cache_read)}</span>
        )}
        {p?.input_cache_write && perMTok(p.input_cache_write) > 0 && (
          <span className="fr-badge">cache write {formatPerMTok(p.input_cache_write)}</span>
        )}
      </div>
      <p className="fr-dim" style={{ marginTop: "0.6rem", fontSize: "0.82rem" }}>
        List price shown per million tokens. The billed unit is settled when the request runs.
      </p>

      {/* The headline OpenRouter model-page feature: the providers serving THIS model, compared. */}
      <ModelProviderComparison modelID={model.id} />

      {model.supported_parameters && model.supported_parameters.length > 0 && (
        <>
          <h2 className="fr-h2" style={{ marginTop: "1.1rem" }}>
            Supported parameters
          </h2>
          <div className="fr-row" style={{ flexWrap: "wrap" }} data-testid="catalog-detail-params">
            {model.supported_parameters.map((sp) => (
              <span key={sp} className="fr-badge">
                {sp}
              </span>
            ))}
          </div>
        </>
      )}
    </div>
  );
}

// ─── Discovery UX: provider comparison · provider directory · rankings (epic #6) ──────
//
// These three views surface the data breadth (#2), endpoint telemetry (#3), and read endpoints
// (#5) now behind the gateway, matching OpenRouter's discovery shape: a per-model
// provider-comparison table (the headline model-page feature), a provider directory, and an
// honestly-labeled rankings leaderboard. Everything is a pure READ — freerouter meters nothing
// here and stores no catalog; the telemetry is MEASURED, and a dimension with no samples renders
// "—" rather than a fabricated number.

// splitModelID splits an author/slug model id on the FIRST slash (oracle §1.3). Returns null for
// an id without a slash (never a catalog id, but guarded so a stray value can't crash a fetch).
function splitModelID(id: string): { author: string; slug: string } | null {
  const i = id.indexOf("/");
  if (i <= 0 || i >= id.length - 1) return null;
  return { author: id.slice(0, i), slug: id.slice(i + 1) };
}

// Telemetry display helpers: a null (unsampled) dimension renders an em dash, never a zero.
function fmtUptime(v: number | null): string {
  return v == null ? "—" : `${v.toFixed(1)}%`;
}
function fmtLatency(p: { p50: number } | null): string {
  return p == null ? "—" : `${Math.round(p.p50)} ms`;
}
function fmtThroughput(p: { p50: number } | null): string {
  return p == null ? "—" : `${p.p50.toFixed(1)} tok/s`;
}

// InlineBars is a tiny dependency-free inline-SVG horizontal bar chart (no chart library). It
// scales each row's bar to the series max and prints the display value beside it — used for the
// price / throughput comparison. Theme-aware via CSS (fill from the accent + text tokens).
function InlineBars({
  items,
  testid,
}: {
  items: { label: string; value: number; display: string }[];
  testid?: string;
}) {
  const max = Math.max(1, ...items.map((i) => (Number.isFinite(i.value) ? i.value : 0)));
  const rowH = 26;
  const h = Math.max(rowH, items.length * rowH);
  return (
    <svg
      className="fr-bars"
      viewBox={`0 0 300 ${h}`}
      width="100%"
      height={h}
      role="img"
      aria-label="comparison bars"
      data-testid={testid}
    >
      {items.map((it, i) => {
        const y = i * rowH;
        const w = Math.max(2, (Math.max(0, it.value) / max) * 150);
        return (
          <g key={it.label + i}>
            <text x={0} y={y + 15} className="fr-bar-label">
              {it.label.length > 14 ? it.label.slice(0, 13) + "…" : it.label}
            </text>
            <rect x={96} y={y + 5} width={w} height={14} rx={3} className="fr-bar-rect" />
            <text x={96 + w + 5} y={y + 16} className="fr-bar-value">
              {it.display}
            </text>
          </g>
        );
      })}
    </svg>
  );
}

// ModelProviderComparison is the per-model provider-comparison TABLE (oracle model page §2.2,
// the headline OpenRouter feature): every provider endpoint serving this model, with price
// (prompt/completion), context, and the MEASURED telemetry (uptime / latency p50 / throughput
// p50 from epic #3). Read from GET /models/:a/:s/endpoints. A price-comparison bar sits above it.
function ModelProviderComparison({ modelID }: { modelID: string }) {
  const [endpoints, setEndpoints] = useState<ModelEndpoint[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    const parts = splitModelID(modelID);
    if (!parts) {
      setError("model id is not in author/slug form");
      return;
    }
    getModelEndpoints(parts.author, parts.slug)
      .then((d) => {
        if (live) setEndpoints(d.endpoints ?? []);
      })
      .catch((e) => {
        if (live) setError((e as Error).message);
      });
    return () => {
      live = false;
    };
  }, [modelID]);

  const priceBars = useMemo(
    () =>
      (endpoints ?? []).map((ep) => ({
        label: ep.provider_name,
        value: perMTok(ep.pricing?.prompt),
        display: formatPerMTok(ep.pricing?.prompt),
      })),
    [endpoints],
  );

  return (
    <div data-testid="model-endpoints" style={{ marginTop: "1.1rem" }}>
      <h2 className="fr-h2">Providers for this model</h2>
      <p className="fr-dim" style={{ fontSize: "0.85rem" }}>
        Each provider endpoint serving this model, compared on price and measured telemetry
        (uptime, latency, throughput). Telemetry is sampled per endpoint; an unsampled figure
        shows <code>—</code> rather than a made-up value.
      </p>

      {error && (
        <p className="fr-dim" data-testid="model-endpoints-error" style={{ marginTop: "0.5rem" }}>
          No provider endpoints to compare for this model.
        </p>
      )}
      {endpoints === null && !error && (
        <p className="fr-dim" data-testid="model-endpoints-loading" style={{ marginTop: "0.5rem" }}>
          Loading providers…
        </p>
      )}

      {endpoints !== null && endpoints.length > 0 && (
        <>
          {priceBars.some((b) => b.value > 0) && (
            <div style={{ margin: "0.6rem 0" }} data-testid="model-endpoints-pricebar">
              <span className="fr-dim" style={{ fontSize: "0.78rem" }}>
                input price per M tokens (lower is cheaper)
              </span>
              <InlineBars items={priceBars} testid="model-endpoints-bars" />
            </div>
          )}
          <div style={{ overflowX: "auto" }}>
            <table
              className="fr-table"
              data-testid="model-endpoints-table"
              style={{ width: "100%", borderCollapse: "collapse", marginTop: "0.4rem" }}
            >
              <thead>
                <tr>
                  <th style={{ textAlign: "left" }}>Provider</th>
                  <th style={{ textAlign: "right" }}>Input $/M</th>
                  <th style={{ textAlign: "right" }}>Output $/M</th>
                  <th style={{ textAlign: "right" }}>Context</th>
                  <th style={{ textAlign: "right" }} data-testid="col-uptime">Uptime</th>
                  <th style={{ textAlign: "right" }} data-testid="col-latency">Latency</th>
                  <th style={{ textAlign: "right" }} data-testid="col-throughput">Throughput</th>
                </tr>
              </thead>
              <tbody>
                {endpoints.map((ep, i) => (
                  <tr
                    key={ep.tag + "|" + i}
                    data-testid="model-endpoint-row"
                    data-provider={ep.provider_name}
                  >
                    <td data-testid="endpoint-provider">{ep.provider_name}</td>
                    <td style={{ textAlign: "right" }} data-testid="endpoint-price-in">
                      {formatPerMTok(ep.pricing?.prompt)}
                    </td>
                    <td style={{ textAlign: "right" }} data-testid="endpoint-price-out">
                      {formatPerMTok(ep.pricing?.completion)}
                    </td>
                    <td style={{ textAlign: "right" }}>
                      {ep.context_length > 0 ? ep.context_length.toLocaleString() : "—"}
                    </td>
                    <td style={{ textAlign: "right" }} data-testid="endpoint-uptime">
                      {fmtUptime(ep.uptime_last_30m)}
                    </td>
                    <td style={{ textAlign: "right" }} data-testid="endpoint-latency">
                      {fmtLatency(ep.latency_last_30m)}
                    </td>
                    <td style={{ textAlign: "right" }} data-testid="endpoint-throughput">
                      {fmtThroughput(ep.throughput_last_30m)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
    </div>
  );
}

// DiscoveryView groups the three discovery surfaces under the Catalog tab with a sub-nav —
// mirroring OpenRouter's separate models / providers / rankings pages. Each surface is its own
// shareable URL (/catalog, /catalog/providers, /catalog/rankings — freerouter-837); models is
// the default at the bare /catalog, so the existing catalog browse (and its e2e) is unchanged.
// (The DiscoverySub type and its path mapping live up top with the URL vocabulary.)
function DiscoveryView({
  onPickModel,
  path,
  navigate,
}: {
  onPickModel: (modelID: string) => void;
  path: string;
  navigate: (path: string, opts?: { replace?: boolean }) => void;
}) {
  const sub = pathToSub(path);
  const setSub = (s: DiscoverySub) => navigate(subToPath(s));
  const label: Record<DiscoverySub, string> = {
    models: "Models",
    providers: "Providers",
    rankings: "Rankings",
  };
  return (
    <div data-testid="discovery-view">
      <nav className="fr-nav fr-subnav" data-testid="discovery-subnav">
        {(["models", "providers", "rankings"] as DiscoverySub[]).map((s) => (
          <button
            key={s}
            className="fr-tab"
            aria-current={sub === s ? "page" : undefined}
            onClick={() => setSub(s)}
            data-testid={`discovery-tab-${s}`}
          >
            {label[s]}
          </button>
        ))}
      </nav>
      {sub === "models" && <CatalogView onPickModel={onPickModel} />}
      {sub === "providers" && <ProviderDirectory />}
      {sub === "rankings" && <RankingsView onPickModel={onPickModel} />}
    </div>
  );
}

// ProviderDirectory lists the distinct providers on this gateway (GET /providers) with their
// catalog-model count and any policy/location metadata the descriptor carries. The model count is
// SERVER-computed (GET /providers/model-counts, keyed by vendor slug) from the endpoint index —
// honest about being a catalog count, not a traffic figure. It is a separate fetch on purpose so
// the oracle /providers item stays drop-in-parseable. It is NOT derived client-side: a model id is
// namespaced by AUTHOR, not by the serving vendor, so an author-prefix join always reads 0
// (freerouter-e36).
function ProviderDirectory() {
  const [providers, setProviders] = useState<ProviderDirEntry[] | null>(null);
  const [counts, setCounts] = useState<Record<string, number>>({});
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    Promise.all([getProviders(), getProviderModelCounts().catch(() => ({}) as Record<string, number>)])
      .then(([ps, cs]) => {
        if (!live) return;
        setProviders(ps);
        setCounts(cs);
      })
      .catch((e) => {
        if (live) setError((e as Error).message);
      });
    return () => {
      live = false;
    };
  }, []);

  return (
    <div className="fr-card" data-testid="provider-directory">
      <h2 className="fr-h2">Provider directory</h2>
      <p className="fr-dim">
        Every provider serving models on this gateway (<code>GET /providers</code>), with the
        number of catalog models under its namespace and any policy metadata it publishes.
        The list is derived from the registered adapters, not a stored table.
      </p>

      {error && (
        <p className="fr-error" data-testid="provider-directory-error" style={{ marginTop: "0.5rem" }}>
          {error}
        </p>
      )}
      {providers === null && !error && (
        <p className="fr-dim" data-testid="provider-directory-loading" style={{ marginTop: "0.5rem" }}>
          Loading providers…
        </p>
      )}
      {providers !== null && providers.length === 0 && !error && (
        <p className="fr-dim" data-testid="provider-directory-empty" style={{ marginTop: "0.5rem" }}>
          No providers registered on this gateway yet.
        </p>
      )}

      {providers !== null && providers.length > 0 && (
        <div
          style={{
            marginTop: "1rem",
            display: "grid",
            gap: "0.75rem",
            gridTemplateColumns: "repeat(auto-fill, minmax(240px, 1fr))",
          }}
          data-testid="provider-directory-list"
        >
          {providers.map((p) => (
            <div
              key={p.slug}
              className="fr-card"
              data-testid="provider-row"
              data-slug={p.slug}
              style={{ padding: "1rem", display: "flex", flexDirection: "column", gap: "0.4rem" }}
            >
              <strong data-testid="provider-name">{p.name}</strong>
              <code className="fr-dim" style={{ fontSize: "0.78rem" }}>
                {p.slug}
              </code>
              <div className="fr-row" style={{ flexWrap: "wrap", marginTop: "0.2rem" }}>
                <span className="fr-badge" data-testid="provider-modelcount">
                  {counts[p.slug] ?? 0} model{(counts[p.slug] ?? 0) === 1 ? "" : "s"}
                </span>
                {p.headquarters && <span className="fr-badge">HQ {p.headquarters}</span>}
                {p.datacenters && p.datacenters.length > 0 && (
                  <span className="fr-badge">{p.datacenters.length} DC</span>
                )}
              </div>
              {p.terms_of_service_url && (
                <a
                  className="fr-badge"
                  href={p.terms_of_service_url}
                  target="_blank"
                  rel="noreferrer"
                  style={{ alignSelf: "flex-start" }}
                >
                  Terms
                </a>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

// RankingsView is an honestly-labeled leaderboard over the provider ENDPOINTS across the whole
// catalog. It fetches every model's endpoints and ranks the flattened rows by a client-side
// metric the data actually supports — lowest price, or the MEASURED throughput / latency / uptime
// (epic #3). It is explicitly NOT OpenRouter's traffic-weighted ranking: freerouter has no
// request-volume data yet, and the view says so.
type RankMetric = "price" | "throughput" | "latency" | "uptime";
interface RankRow {
  modelID: string;
  modelName: string;
  provider: string;
  priceIn: number;
  throughput: number | null;
  latency: number | null;
  uptime: number | null;
}
function RankingsView({ onPickModel }: { onPickModel: (modelID: string) => void }) {
  const [rows, setRows] = useState<RankRow[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [metric, setMetric] = useState<RankMetric>("price");

  useEffect(() => {
    let live = true;
    (async () => {
      try {
        const models = await getModels();
        const results = await Promise.all(
          models.map(async (m) => {
            const parts = splitModelID(m.id);
            if (!parts) return [] as RankRow[];
            try {
              const d = await getModelEndpoints(parts.author, parts.slug);
              return (d.endpoints ?? []).map((ep) => ({
                modelID: m.id,
                modelName: m.name ?? m.id,
                provider: ep.provider_name,
                priceIn: perMTok(ep.pricing?.prompt),
                throughput: ep.throughput_last_30m ? ep.throughput_last_30m.p50 : null,
                latency: ep.latency_last_30m ? ep.latency_last_30m.p50 : null,
                uptime: ep.uptime_last_30m,
              }));
            } catch {
              return [] as RankRow[];
            }
          }),
        );
        if (live) setRows(results.flat());
      } catch (e) {
        if (live) setError((e as Error).message);
      }
    })();
    return () => {
      live = false;
    };
  }, []);

  // Rank by the chosen metric. Rows missing a measured metric sort to the tail (never invented).
  const ranked = useMemo(() => {
    const rs = (rows ?? []).slice();
    const tail = Number.POSITIVE_INFINITY;
    rs.sort((a, b) => {
      switch (metric) {
        case "throughput":
          return (b.throughput ?? -1) - (a.throughput ?? -1);
        case "latency":
          return (a.latency ?? tail) - (b.latency ?? tail);
        case "uptime":
          return (b.uptime ?? -1) - (a.uptime ?? -1);
        default:
          return a.priceIn - b.priceIn;
      }
    });
    return rs;
  }, [rows, metric]);

  const metricCell = (r: RankRow): string => {
    switch (metric) {
      case "throughput":
        return fmtThroughput(r.throughput != null ? { p50: r.throughput } : null);
      case "latency":
        return fmtLatency(r.latency != null ? { p50: r.latency } : null);
      case "uptime":
        return fmtUptime(r.uptime);
      default:
        return r.priceIn === 0 ? "Free" : `$${r.priceIn.toFixed(2)}/M`;
    }
  };

  const metricValue = (r: RankRow): number => {
    switch (metric) {
      case "throughput":
        return r.throughput ?? 0;
      case "latency":
        return r.latency ?? 0;
      case "uptime":
        return r.uptime ?? 0;
      default:
        return r.priceIn;
    }
  };

  const bars = useMemo(
    () =>
      ranked.slice(0, 8).map((r) => ({
        label: r.provider,
        value: metricValue(r),
        display: metricCell(r),
      })),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [ranked, metric],
  );

  return (
    <div className="fr-card" data-testid="rankings-view">
      <h2 className="fr-h2">Rankings</h2>
      <p className="fr-dim">
        A leaderboard of provider endpoints across the catalog, ranked by a metric the data
        supports. There&apos;s no request-volume data yet, so this isn&apos;t a popularity ranking. It
        ranks by price or measured telemetry, and tells you which.
      </p>

      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap" }}>
        <select
          className="fr-input"
          value={metric}
          onChange={(e) => setMetric(e.target.value as RankMetric)}
          style={{ maxWidth: 260 }}
          data-testid="rankings-metric"
        >
          <option value="price">Rank by: lowest input price</option>
          <option value="throughput">Rank by: highest throughput (measured)</option>
          <option value="latency">Rank by: lowest latency (measured)</option>
          <option value="uptime">Rank by: highest uptime (measured)</option>
        </select>
      </div>

      {error && (
        <p className="fr-error" data-testid="rankings-error" style={{ marginTop: "0.5rem" }}>
          {error}
        </p>
      )}
      {rows === null && !error && (
        <p className="fr-dim" data-testid="rankings-loading" style={{ marginTop: "0.5rem" }}>
          Loading rankings…
        </p>
      )}
      {rows !== null && ranked.length === 0 && !error && (
        <p className="fr-dim" data-testid="rankings-empty" style={{ marginTop: "0.5rem" }}>
          No endpoints to rank yet.
        </p>
      )}

      {ranked.length > 0 && (
        <>
          {bars.some((b) => b.value > 0) && (
            <div style={{ margin: "0.6rem 0" }} data-testid="rankings-bars-wrap">
              <InlineBars items={bars} testid="rankings-bars" />
            </div>
          )}
          <div style={{ overflowX: "auto" }}>
            <table
              className="fr-table"
              data-testid="rankings-table"
              style={{ width: "100%", borderCollapse: "collapse", marginTop: "0.4rem" }}
            >
              <thead>
                <tr>
                  <th style={{ textAlign: "right" }}>#</th>
                  <th style={{ textAlign: "left" }}>Model</th>
                  <th style={{ textAlign: "left" }}>Provider</th>
                  <th style={{ textAlign: "right" }} data-testid="rankings-metric-col">
                    {metric === "price"
                      ? "Input $/M"
                      : metric === "throughput"
                        ? "Throughput"
                        : metric === "latency"
                          ? "Latency"
                          : "Uptime"}
                  </th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {ranked.map((r, i) => (
                  <tr key={r.modelID + "|" + r.provider + "|" + i} data-testid="rankings-row">
                    <td style={{ textAlign: "right" }} data-testid="rankings-rank">
                      {i + 1}
                    </td>
                    <td>
                      <code style={{ fontSize: "0.8rem" }}>{r.modelName}</code>
                    </td>
                    <td>{r.provider}</td>
                    <td style={{ textAlign: "right" }} data-testid="rankings-metric-value">
                      {metricCell(r)}
                    </td>
                    <td style={{ textAlign: "right" }}>
                      <button
                        className="fr-btn fr-btn-ghost"
                        onClick={() => onPickModel(r.modelID)}
                        data-testid="rankings-try"
                      >
                        Try
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
    </div>
  );
}

// ─── Chat playground: a real multi-turn conversation surface (oracle §2.3, epic #7) ──
//
// The playground is a genuine chatroom, not a single-shot box: it keeps the running
// conversation client-side (the gateway is stateless — the client owns the thread) and sends
// the FULL history — an optional system message, every prior turn, then the new user turn —
// on every request. The assistant reply streams token-by-token into the newest turn. On top of
// the thread it surfaces the OpenAI sampling controls (temperature / max_tokens / top_p) the
// gateway already threads router→adapter→upstream, and an optional two-model COMPARE mode that
// fans the same prompt to two models side by side. When a stream ends it hands the completion's
// generation id up so the usage panel reads that request's metered cost back from the ledger.

// Turn is one rendered conversation message. system prompts are held separately (a single
// editable field applied at the top of every request), so a Turn is only ever user/assistant.
interface Turn {
  role: "user" | "assistant";
  content: string;
}

// buildRequestMessages assembles the exact array a request sends: the system message (when
// non-empty) at the top, then every prior turn, then the new user turn. The whole history is
// sent each time because the gateway holds no conversation — the client is the source of truth.
function buildRequestMessages(system: string, turns: Turn[], userContent: string): ChatMessage[] {
  const msgs: ChatMessage[] = [];
  const sys = system.trim();
  if (sys) msgs.push({ role: "system", content: sys });
  for (const t of turns) msgs.push({ role: t.role, content: t.content });
  msgs.push({ role: "user", content: userContent });
  return msgs;
}

// parseChatParams reads the three sampling controls, dropping any that is blank or invalid so
// the provider default applies — empty is NOT sent as 0 (that would pin the sampler).
function parseChatParams(temperature: string, maxTokens: string, topP: string): ChatParams {
  const p: ChatParams = {};
  if (temperature.trim() !== "") {
    const t = Number(temperature);
    if (Number.isFinite(t)) p.temperature = t;
  }
  if (maxTokens.trim() !== "") {
    const m = Number(maxTokens);
    if (Number.isInteger(m) && m > 0) p.max_tokens = m;
  }
  if (topP.trim() !== "") {
    const tp = Number(topP);
    if (Number.isFinite(tp)) p.top_p = tp;
  }
  return p;
}

// appendToLastTurn appends a streamed fragment to the last (assistant placeholder) turn.
function appendToLastTurn(prev: Turn[], text: string): Turn[] {
  if (prev.length === 0) return prev;
  const copy = prev.slice();
  const last = copy[copy.length - 1];
  copy[copy.length - 1] = { ...last, content: last.content + text };
  return copy;
}

// ChatThread renders a conversation as a bubble list. The single NEWEST assistant bubble
// carries data-testid="chat-reply" (tagReply) so the streamed reply is uniquely selectable —
// the invariant the dogfood / activity specs assert against across multiple sends.
function ChatThread({ turns, keyPrefix, tagReply }: { turns: Turn[]; keyPrefix: string; tagReply: boolean }) {
  let lastAssistant = -1;
  for (let i = turns.length - 1; i >= 0; i--) {
    if (turns[i].role === "assistant") {
      lastAssistant = i;
      break;
    }
  }
  return (
    <>
      {turns.map((t, i) => {
        const isReply = tagReply && i === lastAssistant;
        return (
          <div key={keyPrefix + i} className={"fr-msg fr-msg-" + t.role} data-testid={"chat-msg-" + t.role}>
            <span className="fr-msg-role">{t.role}</span>
            <div className="fr-msg-body" {...(isReply ? { "data-testid": "chat-reply" } : {})}>
              {t.content || (t.role === "assistant" ? "…" : "")}
            </div>
          </div>
        );
      })}
    </>
  );
}

function ChatPlayground({
  token,
  preselectedModel,
  lastGen,
  credits,
  onCompletion,
}: {
  token: string;
  // preselectedModel is the model the Catalog handed off (oracle §2.2 "Try this model").
  // Empty means auto-select the first catalog model — the default when the user opens Chat
  // directly without browsing.
  preselectedModel: string;
  lastGen: Generation | null;
  credits: Credits | null;
  onCompletion: (generationId: string) => void | Promise<void>;
}) {
  const [models, setModels] = useState<string[]>([]);
  const [presets, setPresets] = useState<Preset[]>([]);
  const [appliedPreset, setAppliedPreset] = useState("");
  const [modelA, setModelA] = useState(preselectedModel);
  const [modelB, setModelB] = useState("");
  const [compare, setCompare] = useState(false);
  const [system, setSystem] = useState("");
  const [turnsA, setTurnsA] = useState<Turn[]>([]);
  const [turnsB, setTurnsB] = useState<Turn[]>([]);
  const [input, setInput] = useState("");
  const [streaming, setStreaming] = useState(false);
  const [usage, setUsage] = useState<MeteredUsage | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [temperature, setTemperature] = useState("");
  const [maxTokens, setMaxTokens] = useState("");
  const [topP, setTopP] = useState("");
  const abortsRef = useRef<Array<() => void>>([]);

  useEffect(() => {
    let live = true;
    getModels()
      .then((ms) => {
        if (!live) return;
        // Only CHAT-capable models belong in the playground picker: a chat request to an
        // embedding / image / speech model 502s ("all providers failed"). The catalog still
        // lists every model; the playground offers only those usable at /chat/completions.
        const chat = ms.filter(isChatModel);
        const ids = (chat.length > 0 ? chat : ms).map((m) => m.id);
        setModels(ids);
        // Keep a Catalog-handed-off (or user-typed) model; otherwise default to the first
        // CHAT model — never an image/embedding model that would fail on send.
        setModelA((cur) => cur || ids[0] || "");
        // The compare column defaults to the SECOND catalog chat model when one exists.
        setModelB((cur) => cur || ids[1] || "");
      })
      .catch(() => {
        /* catalog unavailable; the user can still type a model id */
      });
    return () => {
      live = false;
    };
  }, []);

  // Load the tenant's saved presets so the playground can apply one into the compose form.
  useEffect(() => {
    let live = true;
    listPresets(token)
      .then((ps) => {
        if (live) setPresets(ps);
      })
      .catch(() => {
        /* presets unavailable; the rest of the playground still works */
      });
    return () => {
      live = false;
    };
  }, [token]);

  // applyPreset loads a saved preset's config into the compose form (model + system + params).
  // It only populates the form — the request is composed from these fields as usual; nothing is
  // sent yet. Empty selection is a no-op.
  const applyPreset = useCallback(
    (slug: string) => {
      setAppliedPreset(slug);
      const p = presets.find((x) => x.slug === slug);
      if (!p) return;
      if (p.model) setModelA(p.model);
      setSystem(p.system_prompt ?? "");
      setTemperature(p.temperature != null ? String(p.temperature) : "");
      setMaxTokens(p.max_tokens != null ? String(p.max_tokens) : "");
      setTopP(p.top_p != null ? String(p.top_p) : "");
      if (p.temperature != null || p.max_tokens != null || p.top_p != null) setShowAdvanced(true);
    },
    [presets],
  );

  // A later Catalog pick (while this playground is already mounted) overrides the selection.
  useEffect(() => {
    if (preselectedModel) setModelA(preselectedModel);
  }, [preselectedModel]);

  // Abort any in-flight streams on unmount.
  useEffect(() => () => abortsRef.current.forEach((a) => a()), []);

  const send = useCallback(() => {
    const content = input.trim();
    const mA = modelA.trim();
    if (!content || !mA || streaming) return;
    if (compare && modelB.trim() === "") return;

    setError(null);
    setUsage(null);
    // The composer text is intentionally NOT cleared on send: the send button re-enables when
    // the stream settles (streaming flips false) with the prompt still present, and typing a
    // new message overwrites it. Reset is the explicit "clear" action.

    const params = parseChatParams(temperature, maxTokens, topP);
    const lanes = compare ? 2 : 1;
    let pending = lanes;
    const finishOne = () => {
      pending -= 1;
      if (pending <= 0) setStreaming(false);
    };
    setStreaming(true);
    abortsRef.current = [];

    // Lane A drives the shared usage panel (its generation id + settled usage), so the
    // single-model dogfood / activity assertions are unchanged. The history sent is snapshotted
    // BEFORE the optimistic user+placeholder append, so it excludes the turn being asked now.
    const msgsA = buildRequestMessages(system, turnsA, content);
    setTurnsA((prev) => [...prev, { role: "user", content }, { role: "assistant", content: "" }]);
    abortsRef.current.push(
      streamChat(
        token,
        mA,
        msgsA,
        {
          onDelta: (t) => setTurnsA((prev) => appendToLastTurn(prev, t)),
          onDone: ({ generationId, usage }) => {
            setUsage(usage);
            void onCompletion(generationId);
            finishOne();
          },
          onError: (e) => {
            setError(e.message);
            finishOne();
          },
        },
        params,
      ),
    );

    if (compare) {
      const mB = modelB.trim();
      const msgsB = buildRequestMessages(system, turnsB, content);
      setTurnsB((prev) => [...prev, { role: "user", content }, { role: "assistant", content: "" }]);
      abortsRef.current.push(
        streamChat(
          token,
          mB,
          msgsB,
          {
            onDelta: (t) => setTurnsB((prev) => appendToLastTurn(prev, t)),
            onDone: () => finishOne(),
            onError: (e) => {
              setError(e.message);
              finishOne();
            },
          },
          params,
        ),
      );
    }
  }, [input, modelA, modelB, compare, streaming, system, turnsA, turnsB, temperature, maxTokens, topP, token, onCompletion]);

  // reset clears the conversation (both lanes) and aborts any in-flight stream. The system
  // prompt and params are settings, not conversation, so they survive a reset.
  const reset = useCallback(() => {
    abortsRef.current.forEach((a) => a());
    abortsRef.current = [];
    setTurnsA([]);
    setTurnsB([]);
    setInput("");
    setUsage(null);
    setError(null);
    setStreaming(false);
  }, []);

  const sendDisabled = streaming || input.trim() === "" || modelA.trim() === "" || (compare && modelB.trim() === "");

  return (
    <>
      <div className="fr-card" data-testid="chat-playground">
        <h2 className="fr-h2">Chat playground</h2>
        <p className="fr-dim">
          A real multi-turn conversation over the gateway's OpenAI-compatible{" "}
          <code>/chat/completions</code>. The whole thread (system prompt, prior turns, and your
          new message) is sent each request; the reply streams token by token, and every token is
          metered as it runs.
        </p>

        {/* System prompt — applied at the top of every request. */}
        <label className="fr-dim" style={{ display: "block", marginTop: "0.75rem", fontSize: "0.85rem" }}>
          System prompt
        </label>
        <textarea
          className="fr-input"
          placeholder="Optional, e.g. You are a terse assistant."
          value={system}
          onChange={(e) => setSystem(e.target.value)}
          rows={2}
          style={{ marginTop: "0.25rem", resize: "vertical", fontFamily: "var(--fr-font)" }}
          data-testid="chat-system"
        />

        {/* Model picker(s) + compare toggle. */}
        <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap", alignItems: "center" }}>
          <input
            className="fr-input"
            list="fr-model-list"
            placeholder="model id (e.g. gpt-x)"
            value={modelA}
            onChange={(e) => setModelA(e.target.value)}
            style={{ maxWidth: 260 }}
            data-testid="chat-model"
          />
          {compare && (
            <input
              className="fr-input"
              list="fr-model-list"
              placeholder="compare model id"
              value={modelB}
              onChange={(e) => setModelB(e.target.value)}
              style={{ maxWidth: 260 }}
              data-testid="chat-model-b"
            />
          )}
          <datalist id="fr-model-list">
            {models.map((id) => (
              <option key={id} value={id} />
            ))}
          </datalist>
          <label className="fr-dim" style={{ display: "inline-flex", alignItems: "center", gap: "0.35rem", fontSize: "0.85rem" }}>
            <input
              type="checkbox"
              checked={compare}
              onChange={(e) => setCompare(e.target.checked)}
              data-testid="chat-compare-toggle"
            />
            Compare two models
          </label>
          <button
            className="fr-btn fr-btn-ghost"
            onClick={() => setShowAdvanced((s) => !s)}
            data-testid="chat-advanced-toggle"
            aria-expanded={showAdvanced}
          >
            {showAdvanced ? "Hide parameters" : "Parameters"}
          </button>
          {presets.length > 0 && (
            <label className="fr-dim" style={{ display: "inline-flex", alignItems: "center", gap: "0.35rem", fontSize: "0.85rem" }}>
              Apply preset
              <select
                className="fr-input"
                value={appliedPreset}
                onChange={(e) => applyPreset(e.target.value)}
                data-testid="chat-preset"
                style={{ maxWidth: 200 }}
              >
                <option value="">— none —</option>
                {presets.map((p) => (
                  <option key={p.slug} value={p.slug}>
                    {p.name}
                  </option>
                ))}
              </select>
            </label>
          )}
        </div>

        {/* Advanced sampling controls — empty leaves the provider default. */}
        {showAdvanced && (
          <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap" }} data-testid="chat-advanced">
            <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
              temperature
              <input
                className="fr-input"
                type="number"
                step="0.1"
                min="0"
                max="2"
                placeholder="default"
                value={temperature}
                onChange={(e) => setTemperature(e.target.value)}
                style={{ maxWidth: 130 }}
                data-testid="chat-temperature"
              />
            </label>
            <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
              max_tokens
              <input
                className="fr-input"
                type="number"
                step="1"
                min="1"
                placeholder="default"
                value={maxTokens}
                onChange={(e) => setMaxTokens(e.target.value)}
                style={{ maxWidth: 130 }}
                data-testid="chat-max-tokens"
              />
            </label>
            <label className="fr-dim" style={{ display: "inline-flex", flexDirection: "column", fontSize: "0.78rem", gap: "0.2rem" }}>
              top_p
              <input
                className="fr-input"
                type="number"
                step="0.05"
                min="0"
                max="1"
                placeholder="default"
                value={topP}
                onChange={(e) => setTopP(e.target.value)}
                style={{ maxWidth: 130 }}
                data-testid="chat-top-p"
              />
            </label>
          </div>
        )}

        {/* Conversation thread — linear for a single model, two columns when comparing. */}
        {compare ? (
          <div className="fr-compare" data-testid="chat-compare" style={{ marginTop: "0.9rem" }}>
            <div className="fr-compare-col" data-testid="chat-compare-a" data-model={modelA}>
              <span className="fr-badge" style={{ marginBottom: "0.4rem" }}>{modelA || "model A"}</span>
              <ChatThread turns={turnsA} keyPrefix="a" tagReply={true} />
            </div>
            <div className="fr-compare-col" data-testid="chat-compare-b" data-model={modelB}>
              <span className="fr-badge" style={{ marginBottom: "0.4rem" }}>{modelB || "model B"}</span>
              <ChatThread turns={turnsB} keyPrefix="b" tagReply={false} />
            </div>
          </div>
        ) : (
          <div className="fr-thread" data-testid="chat-thread" style={{ marginTop: "0.9rem" }}>
            {turnsA.length === 0 ? (
              <p className="fr-dim" data-testid="chat-empty">No messages yet. Say something to start the conversation.</p>
            ) : (
              <ChatThread turns={turnsA} keyPrefix="a" tagReply={true} />
            )}
          </div>
        )}

        {/* Composer. */}
        <div className="fr-row" style={{ marginTop: "0.75rem" }}>
          <input
            className="fr-input"
            placeholder="Ask something…"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") send();
            }}
            data-testid="chat-prompt"
          />
          <button
            className="fr-btn"
            onClick={send}
            disabled={sendDisabled}
            data-testid="chat-send"
          >
            {streaming ? "Streaming…" : "Send"}
          </button>
          <button
            className="fr-btn fr-btn-ghost"
            onClick={reset}
            disabled={turnsA.length === 0 && turnsB.length === 0 && !streaming}
            data-testid="chat-reset"
          >
            Reset
          </button>
        </div>
        {error && <p className="fr-error" data-testid="chat-error" style={{ marginTop: "0.5rem" }}>{error}</p>}
      </div>

      <UsagePanel
        title="This request"
        usage={usage}
        lastGen={lastGen}
        credits={credits}
        emptyHint="Send a prompt to see its metered cost, read back from the ledger."
      />
    </>
  );
}

// UsagePanel renders the live usage read: the metered cost of the last request and the
// tenant's remaining balance — every number sourced FROM the linked ledger (the
// final usage chunk's settled cost, then GET /generation + GET /credits). freerouter
// computes none of it.
function UsagePanel({
  title,
  usage,
  lastGen,
  credits,
  emptyHint,
}: {
  title: string;
  usage: MeteredUsage | null;
  lastGen: Generation | null;
  credits: Credits | null;
  emptyHint: string;
}) {
  const cost = lastGen?.total_cost ?? usage?.cost ?? null;
  const promptTokens = lastGen?.tokens_prompt ?? usage?.prompt_tokens ?? null;
  const completionTokens = lastGen?.tokens_completion ?? usage?.completion_tokens ?? null;

  return (
    <div className="fr-card" data-testid="usage-panel">
      <h2 className="fr-h2">{title}</h2>
      {cost === null && credits === null ? (
        <p className="fr-dim">{emptyHint}</p>
      ) : (
        <div className="fr-row" style={{ flexWrap: "wrap" }}>
          {cost !== null && (
            <span className="fr-badge" data-testid="usage-cost">
              cost {formatUSD(cost)}
            </span>
          )}
          {promptTokens !== null && completionTokens !== null && (
            <span className="fr-badge" data-testid="usage-tokens">
              tokens {promptTokens} + {completionTokens}
            </span>
          )}
          {lastGen && (
            <span className="fr-badge" data-testid="usage-generation">
              generation {lastGen.id}
            </span>
          )}
          {credits && (
            <span className="fr-badge" data-testid="usage-balance">
              balance {formatUSD(credits.total_credits)}
            </span>
          )}
          {lastGen && (
            <span className="fr-badge">{lastGen.is_byok ? "BYOK" : "operator custody"}</span>
          )}
        </div>
      )}
      <p className="fr-dim" style={{ marginTop: "0.6rem", fontSize: "0.82rem" }}>
        Read live from your metered ledger; nothing is stored here.
      </p>
    </div>
  );
}

// UsageView is the Usage tab (oracle §2.4/§2.5): the tenant's wallet balance and the most
// recent request's metered cost, both READ from the linked ledger. A refresh re-reads the
// balance straight from the metering seam.
function UsageView({
  token,
  credits,
  lastGen,
  refreshCredits,
  checkoutReturn = false,
}: {
  token: string;
  credits: Credits | null;
  lastGen: Generation | null;
  refreshCredits: () => void | Promise<void>;
  // checkoutReturn is true when the Usage tab is entered via the Polar success_url — it
  // enters the "payment processing…" poll that resolves when the wallet balance rises.
  checkoutReturn?: boolean;
}) {
  const [busy, setBusy] = useState(false);
  const [toppingUp, setToppingUp] = useState(false);
  const [amount, setAmount] = useState("5");
  const [topUpError, setTopUpError] = useState<string | null>(null);

  // Buy-credits (real payment) state, kept separate from the TEST top-up above it. `buying`
  // guards the redirect action; `checkoutUnavailable` renders the clean 503 state; `checkoutErr`
  // carries any other failure. `returnPhase` drives the post-redirect processing → received poll.
  const [buying, setBuying] = useState(false);
  const [checkoutUnavailable, setCheckoutUnavailable] = useState(false);
  const [checkoutErr, setCheckoutErr] = useState<string | null>(null);
  const [returnPhase, setReturnPhase] = useState<"none" | "processing" | "received">(
    checkoutReturn ? "processing" : "none",
  );

  // On first open, pull the current balance so the wallet shows even before any chat.
  useEffect(() => {
    if (credits === null) void refreshCredits();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // buyCredits opens a Polar hosted checkout for THIS tenant and redirects the tab to it.
  // The gateway stamps the caller's billing terminus as metadata.account_id, so the order
  // credits this wallet; freerouter computes no balance. The token + pre-checkout balance are
  // stashed for the redirect round trip (see the carry note at the top of the file) so the
  // return can poll. On the degrade-clean 503 the clean unavailable state is shown instead.
  const buyCredits = useCallback(async () => {
    setCheckoutErr(null);
    setCheckoutUnavailable(false);
    setBuying(true);
    try {
      ssSet(CHECKOUT_TOKEN_KEY, token);
      ssSet(CHECKOUT_PREBALANCE_KEY, String(credits?.balance_micro ?? 0));
      const { checkout_url } = await createCheckout(token, { productID: CHECKOUT_PRODUCT });
      // Redirect the whole tab to Polar's hosted checkout (payment-payout §1 outcome 6).
      window.location.href = checkout_url;
    } catch (e) {
      // We did not leave — scrub the round-trip carry.
      ssDel(CHECKOUT_TOKEN_KEY);
      ssDel(CHECKOUT_PREBALANCE_KEY);
      if (e instanceof CheckoutUnavailableError) {
        setCheckoutUnavailable(true);
      } else {
        setCheckoutErr((e as Error).message);
      }
      setBuying(false);
    }
  }, [token, credits]);

  // On return from checkout, poll the wallet until the credit lands (balance rises above the
  // stashed pre-checkout balance). The webhook credits server-side, so this is a pure read of
  // GET /credits through the seam — freerouter derives nothing. Manual Refresh stays available.
  useEffect(() => {
    if (!checkoutReturn) return;
    let cancelled = false;
    const preRaw = ssGet(CHECKOUT_PREBALANCE_KEY);
    const pre = preRaw === null ? NaN : Number(preRaw);
    setReturnPhase("processing");
    (async () => {
      for (let i = 0; i < 15 && !cancelled; i++) {
        try {
          const c = await getCredits(token);
          await refreshCredits();
          if (!Number.isFinite(pre) || c.balance_micro > pre) {
            if (!cancelled) setReturnPhase("received");
            ssDel(CHECKOUT_PREBALANCE_KEY);
            return;
          }
        } catch {
          /* transient read failure — keep polling */
        }
        await sleep(1000);
      }
      // Exhausted without a detected rise: leave the shown balance and drop the spinner; the
      // manual Refresh remains the fallback (never a raw error).
      if (!cancelled) setReturnPhase("none");
      ssDel(CHECKOUT_PREBALANCE_KEY);
    })();
    return () => {
      cancelled = true;
    };
  }, [checkoutReturn, token, refreshCredits]);

  const refresh = useCallback(async () => {
    setBusy(true);
    try {
      await refreshCredits();
    } finally {
      setBusy(false);
    }
  }, [refreshCredits]);

  // addFunds credits TEST funds to the sub-wallet through the gateway (which writes the
  // linked ledger), then re-reads the balance from GET /credits — the shown number is
  // sourced from the metering seam, not the client. No real payment.
  const addFunds = useCallback(async () => {
    const usd = Number(amount);
    if (!Number.isFinite(usd) || usd <= 0) {
      setTopUpError("enter a positive amount");
      return;
    }
    setToppingUp(true);
    setTopUpError(null);
    try {
      await topUp(token, usd);
      await refreshCredits();
    } catch (e) {
      setTopUpError((e as Error).message);
    } finally {
      setToppingUp(false);
    }
  }, [amount, token, refreshCredits]);

  return (
    <>
      <div className="fr-card" data-testid="usage-wallet">
        <h2 className="fr-h2">Wallet</h2>
        <p className="fr-dim">
          Your account&apos;s own metered balance. It draws on the nearest funded account above you, not a single shared root.
        </p>
        <div className="fr-stats" style={{ marginTop: "1rem" }}>
          <div className="fr-stat">
            <div className="fr-stat-label">balance</div>
            <div className="fr-stat-value fr-accent-num">
              {credits ? formatUSD(credits.total_credits) : "—"}
            </div>
          </div>
          <div className="fr-stat">
            <div className="fr-stat-label">billing terminus</div>
            <div className="fr-stat-value" style={{ fontSize: "0.95rem", wordBreak: "break-all" }}>
              {credits ? credits.billing_account_id : "—"}
            </div>
          </div>
        </div>
        <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap" }}>
          <span className="fr-badge" data-testid="wallet-balance">
            balance {credits ? formatUSD(credits.total_credits) : "…"}
          </span>
          {credits && <span className="fr-badge">terminus {credits.billing_account_id}</span>}
          <button className="fr-btn fr-btn-ghost" onClick={() => void refresh()} disabled={busy}>
            {busy ? "…" : "Refresh"}
          </button>
        </div>

        <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap", alignItems: "center" }}>
          <span className="fr-dim" style={{ fontSize: "0.85rem" }}>Add test funds $</span>
          <input
            className="fr-input"
            type="number"
            min="0"
            step="1"
            value={amount}
            onChange={(e) => setAmount(e.target.value)}
            style={{ maxWidth: 110 }}
            data-testid="topup-amount"
          />
          <button
            className="fr-btn"
            onClick={() => void addFunds()}
            disabled={toppingUp}
            data-testid="topup-submit"
          >
            {toppingUp ? "…" : "Top up"}
          </button>
        </div>
        <p className="fr-dim" style={{ marginTop: "0.5rem", fontSize: "0.8rem" }}>
          Test funds only, credited straight to your balance. No real payment.
        </p>
        {topUpError && (
          <p className="fr-error" data-testid="topup-error" style={{ marginTop: "0.5rem" }}>
            {topUpError}
          </p>
        )}

        {/* Buy credits — REAL payment via a Polar hosted checkout (payment-payout §1, outcome
            6). Redirects the tab to Polar; the order.created webhook credits this wallet
            server-side through the seam, and the return polls GET /credits until it lands. */}
        <hr className="fr-hr" style={{ margin: "1rem 0" }} />
        <div
          className="fr-row"
          style={{ flexWrap: "wrap", alignItems: "center" }}
          data-testid="buy-credits"
        >
          <span className="fr-dim" style={{ fontSize: "0.85rem" }}>
            Buy credits with a card
          </span>
          <button
            className="fr-btn"
            onClick={() => void buyCredits()}
            disabled={buying}
            data-testid="buy-credits-submit"
          >
            {buying ? "…" : "Buy credits"}
          </button>
        </div>
        {returnPhase === "processing" && (
          <p className="fr-dim" data-testid="checkout-processing" style={{ marginTop: "0.5rem" }}>
            Payment processing… your balance updates when the credit lands.
          </p>
        )}
        {returnPhase === "received" && (
          <p className="fr-dim" data-testid="checkout-received" style={{ marginTop: "0.5rem" }}>
            Payment received. Your wallet has been credited.
          </p>
        )}
        {checkoutUnavailable && (
          <p className="fr-dim" data-testid="buy-credits-unavailable" style={{ marginTop: "0.5rem" }}>
            Credit purchase is not available on this gateway yet.
          </p>
        )}
        {checkoutErr && (
          <p className="fr-error" data-testid="buy-credits-error" style={{ marginTop: "0.5rem" }}>
            {checkoutErr}
          </p>
        )}
        <p className="fr-dim" style={{ marginTop: "0.5rem", fontSize: "0.8rem" }}>
          Opens a Polar hosted checkout; the order credits this wallet directly.
        </p>
      </div>

      <UsagePanel
        title="Most recent request"
        usage={null}
        lastGen={lastGen}
        credits={credits}
        emptyHint="Run a chat in the Chat tab to see its metered cost here."
      />

      <ActivityFeed token={token} />
    </>
  );
}

// ActivityFeed is the richer Activity/history dashboard (oracle §2.4, freerouter-20b): the
// tenant's recent generations — model, tokens, per-request cost, time — plus a running spend
// total, all READ from the linked ledger via GET /usage. It is a pure seam-read list; the
// total is a display SUM of the ledger-owned per-request costs (freerouter derives none of
// them and stores no activity). It fetches on mount (the Usage tab remounts on each visit) and
// on an explicit Refresh, so a just-run chat shows up when the tenant returns to this tab.
function ActivityFeed({ token }: { token: string }) {
  const [items, setItems] = useState<UsageItem[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    setBusy(true);
    setError(null);
    try {
      setItems(await getUsage(token));
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token]);

  useEffect(() => {
    void load();
  }, [load]);

  // Running spend = the SUM of the listed generations' settled costs — a display total over
  // ledger-owned numbers, not a freerouter-derived figure.
  const total = useMemo(
    () => (items ?? []).reduce((acc, it) => acc + it.total_cost, 0),
    [items],
  );

  return (
    <div className="fr-card" data-testid="activity-feed">
      <div className="fr-row" style={{ justifyContent: "space-between", flexWrap: "wrap" }}>
        <h2 className="fr-h2" style={{ margin: 0 }}>
          Activity
        </h2>
        <div className="fr-row" style={{ alignItems: "center" }}>
          <span className="fr-badge" data-testid="activity-total">
            total spend {formatUSD(total)}
          </span>
          <button className="fr-btn fr-btn-ghost" onClick={() => void load()} disabled={busy}>
            {busy ? "…" : "Refresh"}
          </button>
        </div>
      </div>
      <p className="fr-dim">
        Your recent requests, with model, tokens, cost, and time, read straight from your metered
        ledger (<code>GET /usage</code>). Nothing is stored here; the total sums the settled
        per-request costs.
      </p>

      {error && (
        <p className="fr-error" data-testid="activity-error" style={{ marginTop: "0.5rem" }}>
          {error}
        </p>
      )}

      {items === null && !error && (
        <p className="fr-dim" data-testid="activity-loading" style={{ marginTop: "0.5rem" }}>
          Loading activity…
        </p>
      )}

      {items !== null && items.length === 0 && !error && (
        <p className="fr-dim" data-testid="activity-empty" style={{ marginTop: "0.5rem" }}>
          No requests yet. Run a chat in the Chat tab to see it here.
        </p>
      )}

      {items !== null && items.length > 0 && (
        <div style={{ marginTop: "0.75rem", overflowX: "auto" }}>
          <table className="fr-table" data-testid="activity-table" style={{ width: "100%", borderCollapse: "collapse" }}>
            <thead>
              <tr>
                <th style={{ textAlign: "left", padding: "0.35rem 0.5rem" }}>Model</th>
                <th style={{ textAlign: "left", padding: "0.35rem 0.5rem" }}>Provider</th>
                <th style={{ textAlign: "right", padding: "0.35rem 0.5rem" }}>Tokens</th>
                <th style={{ textAlign: "right", padding: "0.35rem 0.5rem" }}>Cost</th>
                <th style={{ textAlign: "left", padding: "0.35rem 0.5rem" }}>Time</th>
              </tr>
            </thead>
            <tbody>
              {items.map((it) => (
                <tr key={it.id} data-testid="activity-row" data-generation={it.id}>
                  <td style={{ padding: "0.35rem 0.5rem" }} data-testid="activity-model">
                    <code style={{ fontSize: "0.8rem" }}>{it.model}</code>
                  </td>
                  <td style={{ padding: "0.35rem 0.5rem" }} data-testid="activity-provider">
                    {it.provider_name}
                  </td>
                  <td style={{ padding: "0.35rem 0.5rem", textAlign: "right" }} data-testid="activity-tokens">
                    {it.tokens_prompt} + {it.tokens_completion}
                  </td>
                  <td style={{ padding: "0.35rem 0.5rem", textAlign: "right" }} data-testid="activity-cost">
                    {formatUSD(it.total_cost)}
                  </td>
                  <td className="fr-dim" style={{ padding: "0.35rem 0.5rem", fontSize: "0.8rem" }} data-testid="activity-time">
                    {formatTime(it.created_at)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

// formatTime renders an ISO 8601 timestamp the ledger owns for display. A blank/unparseable
// value falls back to the raw string rather than throwing.
function formatTime(iso: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

// ProviderEarnings is the provider PAYOUT surface (payment-payout §2, outcome 12): a provider
// sees its accrued sub-wallet balance (the running earning credited on each settled consumer
// chat) and withdraws it to an external Polar connected account. The balance is READ from the
// linked ledger via GET /credits; the withdraw calls POST /api/v1/payouts, which runs the
// crash-safe Disburse→Transfer→(paid|refund) orchestration and returns the payout record's
// terminal status. freerouter stands up no ledger here — the accrued balance is the meter's, and
// the record tracks external-transfer status only. A 503 (payouts unconfigured — real payout is
// operator-reserved go-live) shows a clean "not available yet" state, never a raw error.
function ProviderEarnings({ token }: { token: string }) {
  const [credits, setCredits] = useState<Credits | null>(null);
  const [loadErr, setLoadErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [withdrawing, setWithdrawing] = useState(false);
  const [payout, setPayout] = useState<PayoutRecord | null>(null);
  const [unavailable, setUnavailable] = useState(false);
  const [payoutErr, setPayoutErr] = useState<string | null>(null);

  const loadBalance = useCallback(async () => {
    setBusy(true);
    setLoadErr(null);
    try {
      setCredits(await getCredits(token));
    } catch (e) {
      setLoadErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token]);

  useEffect(() => {
    void loadBalance();
  }, [loadBalance]);

  // withdraw pays out the provider's FULL accrued balance (no amount → full balance server-side).
  // The record's terminal status (paid / pending / debited / rejected / failed) is shown either
  // way — the two money-path outcomes (402 rejected, 502 failed) still carry a record. After a
  // successful payout the balance is re-read (the disburse leg decremented the accrued sub-wallet).
  const withdraw = useCallback(async () => {
    setWithdrawing(true);
    setUnavailable(false);
    setPayoutErr(null);
    try {
      const rec = await requestPayout(token);
      setPayout(rec);
      await loadBalance();
    } catch (e) {
      if (e instanceof PayoutUnavailableError) {
        setUnavailable(true);
      } else {
        setPayoutErr((e as Error).message);
      }
    } finally {
      setWithdrawing(false);
    }
  }, [token, loadBalance]);

  const accrued = credits?.total_credits ?? null;
  const canWithdraw = accrued !== null && accrued > 0 && !withdrawing;

  return (
    <div className="fr-card" data-testid="provider-earnings">
      <h2 className="fr-h2">Earnings</h2>
      <p className="fr-dim">
        Your accrued provider balance: the share credited to you on every settled chat through
        your models. Withdraw it to your external payout account.
      </p>
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap", alignItems: "center" }}>
        <span className="fr-badge" data-testid="earnings-balance">
          accrued {accrued !== null ? formatUSD(accrued) : "…"}
        </span>
        <button className="fr-btn fr-btn-ghost" onClick={() => void loadBalance()} disabled={busy}>
          {busy ? "…" : "Refresh"}
        </button>
        <button
          className="fr-btn"
          onClick={() => void withdraw()}
          disabled={!canWithdraw}
          data-testid="withdraw-submit"
        >
          {withdrawing ? "…" : "Withdraw earnings"}
        </button>
      </div>

      {loadErr && (
        <p className="fr-error" data-testid="earnings-error" style={{ marginTop: "0.5rem" }}>
          {loadErr}
        </p>
      )}

      {payout && (
        <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap" }} data-testid="payout-result">
          <span
            className={
              "fr-badge " +
              (payout.status === "paid"
                ? "fr-dot-ok"
                : payout.status === "rejected" || payout.status === "failed"
                  ? "fr-dot-bad"
                  : "")
            }
            data-testid="payout-status"
          >
            payout {payout.status}
          </span>
          <span className="fr-badge" data-testid="payout-amount">
            amount {formatUSD(payout.amount_micro / 1_000_000)}
          </span>
          {payout.transfer_id && (
            <span className="fr-badge" data-testid="payout-transfer">
              transfer {payout.transfer_id}
            </span>
          )}
        </div>
      )}

      {unavailable && (
        <p className="fr-dim" data-testid="payout-unavailable" style={{ marginTop: "0.5rem" }}>
          Payouts are not available on this gateway yet.
        </p>
      )}
      {payoutErr && (
        <p className="fr-error" data-testid="payout-error" style={{ marginTop: "0.5rem" }}>
          {payoutErr}
        </p>
      )}
      <p className="fr-dim" style={{ marginTop: "0.6rem", fontSize: "0.82rem" }}>
        Withdrawing subtracts from your accrued balance and transfers to your Polar connected
        account. freerouter moves no money of its own.
      </p>
    </div>
  );
}

// ProviderOnboard is the SUPPLY-SIDE surface (the moat delta the OpenRouter oracle has no
// mirror for, two-sided-supply §4): a provider submits its vendor's OpenAI-compatible API
// surface and watches the runtime onboarding service generate + GATE + list its descriptor —
// no operator, no code, no redeploy. On success its models are live in the catalog for sale;
// on rejection it sees the exact reason to fix and retry. freerouter compiles nothing: the
// gateway persists a gated descriptor that is routable with zero code action.
function ProviderOnboard({ token }: { token: string }) {
  const [docsUrl, setDocsUrl] = useState("");
  const [baseUrl, setBaseUrl] = useState("");
  const [keyEnv, setKeyEnv] = useState("");
  const [scheme, setScheme] = useState("bearer");
  const [secret, setSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<OnboardResult | null>(null);
  const [error, setError] = useState<string | null>(null);

  const submit = useCallback(async () => {
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      const res = await onboardProvider(token, {
        docs_url: docsUrl.trim(),
        base_url: baseUrl.trim(),
        scheme,
        key_env: keyEnv.trim() || undefined,
        secret: secret.trim() || undefined,
      });
      setResult(res);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [token, docsUrl, baseUrl, keyEnv, scheme, secret]);

  return (
    <div className="fr-card" data-testid="provider-onboard">
      <h2 className="fr-h2">List your models</h2>
      <p className="fr-dim">
        Submit your vendor's OpenAI-compatible API surface. freerouter generates a descriptor and
        tests it against your real endpoint, then lists your models live only if it passes. You
        deploy nothing and we compile nothing.
      </p>

      <div className="fr-row" style={{ marginTop: "0.75rem", flexWrap: "wrap" }}>
        <input
          className="fr-input"
          placeholder="docs URL (https://…/docs)"
          value={docsUrl}
          onChange={(e) => setDocsUrl(e.target.value)}
          style={{ minWidth: 260 }}
          data-testid="onboard-docs-url"
        />
      </div>
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap" }}>
        <input
          className="fr-input"
          placeholder="base URL (https://api.vendor.com/v1)"
          value={baseUrl}
          onChange={(e) => setBaseUrl(e.target.value)}
          style={{ minWidth: 260 }}
          data-testid="onboard-base-url"
        />
      </div>
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap", alignItems: "center" }}>
        <select
          className="fr-input"
          value={scheme}
          onChange={(e) => setScheme(e.target.value)}
          style={{ maxWidth: 160 }}
          data-testid="onboard-scheme"
        >
          <option value="bearer">bearer</option>
          <option value="header">header</option>
          <option value="query">query</option>
          <option value="none">none</option>
        </select>
        <input
          className="fr-input"
          placeholder="key env var (e.g. ACME_KEY)"
          value={keyEnv}
          onChange={(e) => setKeyEnv(e.target.value)}
          style={{ maxWidth: 220 }}
          data-testid="onboard-key-env"
        />
      </div>
      <div className="fr-row" style={{ marginTop: "0.5rem", flexWrap: "wrap" }}>
        <input
          className="fr-input"
          type="password"
          placeholder="provider API key (for the live probe only)"
          value={secret}
          onChange={(e) => setSecret(e.target.value)}
          style={{ minWidth: 260 }}
          data-testid="onboard-secret"
        />
      </div>
      <p className="fr-dim" style={{ marginTop: "0.5rem", fontSize: "0.8rem" }}>
        Your key is used only to probe your endpoint at go-live and to bill requests as they run.
        It is never sent to the descriptor generator and never stored.
      </p>
      <div className="fr-row" style={{ marginTop: "0.5rem" }}>
        <button
          className="fr-btn"
          onClick={() => void submit()}
          disabled={busy || baseUrl.trim() === ""}
          data-testid="onboard-submit"
        >
          {busy ? "Onboarding…" : "Onboard vendor"}
        </button>
      </div>

      {error && (
        <p className="fr-error" data-testid="onboard-error" style={{ marginTop: "0.75rem" }}>
          {error}
        </p>
      )}

      {result && result.ok && (
        <div className="fr-card" data-testid="onboard-listed" style={{ marginTop: "0.9rem" }}>
          <h2 className="fr-h2">Listed live</h2>
          <div className="fr-row" style={{ flexWrap: "wrap" }}>
            <span className="fr-badge" data-testid="onboard-slug">
              vendor {result.slug}
            </span>
            {(result.models ?? []).map((m) => (
              <span key={m} className="fr-badge" data-testid="onboard-model">
                {m}
              </span>
            ))}
            {result.chat_ok && <span className="fr-badge">chat probed</span>}
            {result.stream_ok && <span className="fr-badge">stream probed</span>}
          </div>
          <p className="fr-dim" style={{ marginTop: "0.6rem", fontSize: "0.82rem" }}>
            Gated against your live endpoint and metered one round-trip through the seam. Your
            models are now routable in the catalog.
          </p>
        </div>
      )}

      {result && !result.ok && (
        <div className="fr-card" data-testid="onboard-rejected" style={{ marginTop: "0.9rem" }}>
          <h2 className="fr-h2">Not listed</h2>
          <span className="fr-badge fr-dot-bad" data-testid="onboard-stage">
            rejected at {result.stage}
          </span>
          <p className="fr-error" data-testid="onboard-reason" style={{ marginTop: "0.5rem" }}>
            {result.reason}
          </p>
          <p className="fr-dim" style={{ marginTop: "0.4rem", fontSize: "0.82rem" }}>
            Nothing went live. Fix the surface above and retry.
          </p>
        </div>
      )}
    </div>
  );
}

// Overview is the meter home (design direction "Meter", P1/P3): the shell opens on the
// READING, not a debug panel. It shows the wallet balance as an instrument readout, the
// tenant's line on the tree (the moat made visible — your account, the line above, and the
// billing terminus that actually holds credit), and a strip of recent metered readings.
// Every number is READ from the linked ledger (GET /credits + GET /usage); freerouter derives
// none of it. No fabricated gauge — the balance, lineage, and per-request readings are all real.
function Overview({
  identity,
  token,
  credits,
  refreshCredits,
  onNavigate,
  onSignIn,
}: {
  identity: SessionIdentity;
  token: string;
  credits: Credits | null;
  refreshCredits: () => void | Promise<void>;
  onNavigate: (tab: NavItem) => void;
  onSignIn: (token: string, id: SessionIdentity) => void;
}) {
  // Pull the balance on first open so the meter reads even before any chat (the shell may not
  // have fetched it yet). A transient failure leaves the readout as "—".
  useEffect(() => {
    if (credits === null) void refreshCredits();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const bal = credits ? credits.total_credits : null;
  const inCredit = bal !== null && bal > 0;
  const terminus = credits ? credits.billing_account_id : null;
  // A child tenant has no wallet of its own: its balance is a VIEW of the nearest funded
  // ancestor (the billing terminus). Say so honestly rather than implying a private balance.
  const holdsOwnWallet = terminus !== null && terminus === identity.account_id;
  const pools = credits && credits.pools ? Object.entries(credits.pools) : [];

  return (
    <>
      <div className="fr-meter" data-testid="meter-home">
        <div className="fr-meter-head">
          <span className="fr-eyebrow">Main line · this wallet</span>
          {bal !== null && (
            <span
              className={`fr-stamp ${inCredit ? "fr-stamp-ok" : "fr-stamp-hot"}`}
              data-testid="meter-status"
            >
              {inCredit ? "In credit" : "Depleted"}
            </span>
          )}
        </div>
        <div className="fr-meter-readout">
          <span className="fr-meter-num" data-testid="meter-balance">
            {bal !== null ? formatUSD(bal) : "—"}
          </span>
          <span className="fr-meter-unit">
            {holdsOwnWallet ? "USD remaining on your line" : "USD remaining, drawn from the line above"}
          </span>
        </div>
        <div className="fr-meter-actions">
          <button className="fr-btn" onClick={() => onNavigate("Usage")} data-testid="meter-topup">
            Top up
          </button>
          <button className="fr-btn fr-btn-ghost" onClick={() => onNavigate("Catalog")}>
            Browse models
          </button>
          <button className="fr-btn fr-btn-ghost" onClick={() => onNavigate("Chat")}>
            Open chat
          </button>
        </div>
        {pools.length > 0 && (
          <div className="fr-row" style={{ marginTop: "1rem", flexWrap: "wrap", gap: "0.4rem" }}>
            {pools.map(([name, amt]) => (
              <span key={name} className="fr-badge" data-testid={`meter-pool-${name}`}>
                {name} {formatUSD(amt)}
              </span>
            ))}
          </div>
        )}
      </div>

      {/* The line on the tree — your account, the line above, and the terminus that holds credit.
          This is the panel the design promotes: the moat (infinitely-nested resale) made legible. */}
      <div className="fr-card" data-testid="lineage-panel">
        <span className="fr-eyebrow">Your line on the tree</span>
        <div className="fr-panel" style={{ marginTop: "0.75rem" }}>
          <div className="fr-panel-row">
            <div className="fr-panel-term">
              This account
              <small>where every request you make is metered</small>
            </div>
            <div className="fr-panel-def">
              <span className="fr-mono">account {identity.account_id}</span>
              {identity.is_provider && (
                <span className="fr-badge" data-testid="provider-badge" style={{ marginLeft: "0.5rem" }}>
                  provider
                </span>
              )}
            </div>
          </div>
          <div className="fr-panel-row">
            <div className="fr-panel-term">
              The line above
              <small>the account you nest under</small>
            </div>
            <div className="fr-panel-def">
              <span className="fr-mono">parent {identity.parent_account_id}</span>
            </div>
          </div>
          <div className="fr-panel-row">
            <div className="fr-panel-term">
              Billing terminus
              <small>the nearest line that actually holds credit</small>
            </div>
            <div className="fr-panel-def">
              {terminus === null ? (
                "—"
              ) : holdsOwnWallet ? (
                <span>This account holds its own credit. It is the terminus.</span>
              ) : (
                <span>
                  Draws on <span className="fr-mono">{terminus}</span>, the nearest funded line above you.
                </span>
              )}
            </div>
          </div>
        </div>
      </div>

      <RecentReadings token={token} onNavigate={onNavigate} />

      {!identity.is_provider && <BecomeProviderCard onSignIn={onSignIn} />}
    </>
  );
}

// RecentReadings is the compact instrument strip on the meter home: the last handful of
// metered requests as vertical bars (bar height ∝ that request's settled cost), plus the count
// and running spend. Every value is READ from GET /usage — a real reading, never a decorative
// gauge. The full Activity table lives on the Usage tab; this is the at-a-glance version.
function RecentReadings({ token, onNavigate }: { token: string; onNavigate: (tab: NavItem) => void }) {
  const [items, setItems] = useState<UsageItem[] | null>(null);

  useEffect(() => {
    void (async () => {
      try {
        setItems(await getUsage(token, 16));
      } catch {
        setItems([]);
      }
    })();
  }, [token]);

  const total = useMemo(() => (items ?? []).reduce((a, it) => a + it.total_cost, 0), [items]);
  const max = useMemo(
    () => (items ?? []).reduce((m, it) => Math.max(m, it.total_cost), 0),
    [items],
  );

  return (
    <div className="fr-card" data-testid="recent-readings">
      <div className="fr-row" style={{ justifyContent: "space-between", flexWrap: "wrap", alignItems: "baseline" }}>
        <span className="fr-eyebrow">Recent readings</span>
        <button className="fr-btn fr-btn-ghost" onClick={() => onNavigate("Usage")}>
          See all activity
        </button>
      </div>

      {items === null && (
        <p className="fr-dim" style={{ marginTop: "0.75rem" }}>
          Loading readings…
        </p>
      )}
      {items !== null && items.length === 0 && (
        <p className="fr-dim" data-testid="readings-empty" style={{ marginTop: "0.75rem" }}>
          No requests yet. Open the chat or point an app at your key, and each metered call reads out here.
        </p>
      )}
      {items !== null && items.length > 0 && (
        <>
          <div className="fr-stats" style={{ marginTop: "0.75rem" }}>
            <div className="fr-stat">
              <div className="fr-stat-label">requests</div>
              <div className="fr-stat-value">{items.length}</div>
            </div>
            <div className="fr-stat">
              <div className="fr-stat-label">spend, last {items.length}</div>
              <div className="fr-stat-value fr-accent-num">{formatUSD(total)}</div>
            </div>
          </div>
          <div className="fr-sparkbars" data-testid="readings-bars" style={{ marginTop: "1rem" }}>
            {items
              .slice()
              .reverse()
              .map((it) => (
                <span
                  key={it.id}
                  className="fr-sparkbar"
                  title={`${it.model} · ${formatUSD(it.total_cost)}`}
                  style={{ height: `${max > 0 ? Math.max(6, Math.round((it.total_cost / max) * 100)) : 6}%` }}
                />
              ))}
          </div>
        </>
      )}
    </div>
  );
}

// BecomeProviderCard is the in-shell supply-side entry for an already-signed-in consumer
// (freerouter-6ff, two-sided-supply §4.2 step 1). Becoming a provider mints a FRESH
// provider-flagged tenant through the metering seam and switches this session into it, so
// is_provider flips true and the Provider onboarding tab appears. One account can be both
// buyer and seller; this endpoint mints a distinct provider tenant. Open self-register — no
// operator approval.
function BecomeProviderCard({ onSignIn }: { onSignIn: (token: string, id: SessionIdentity) => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const become = useCallback(async () => {
    setBusy(true);
    setError(null);
    try {
      const s = await becomeProvider("");
      const id = await getSession(s.api_key);
      onSignIn(s.api_key, id);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }, [onSignIn]);

  return (
    <div className="fr-card" data-testid="become-provider-card">
      <h2 className="fr-h2">Sell your inference</h2>
      <p className="fr-dim">
        Become a provider to list your own models for sale. Anyone can sign up, with no operator
        approval; this creates a fresh provider account and signs you into it. The Provider tab
        then lets you connect your vendor.
      </p>
      <div className="fr-row" style={{ marginTop: "0.5rem" }}>
        <button
          className="fr-btn"
          onClick={() => void become()}
          disabled={busy}
          data-testid="shell-become-provider"
        >
          {busy ? "…" : "Become a provider"}
        </button>
      </div>
      {error && (
        <p className="fr-error" data-testid="shell-become-provider-error" style={{ marginTop: "0.5rem" }}>
          {error}
        </p>
      )}
    </div>
  );
}

