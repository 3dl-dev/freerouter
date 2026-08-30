import { useCallback, useEffect, useState } from "react";

// router.ts — the freerouter shell's URL is the single source of truth for which view is
// showing, so every distinct view is addressable by a path that can be copied, shared, and
// walked with the browser Back/Forward buttons (freerouter-837). This is a hand-rolled
// History API sync, NOT a router dependency, on purpose: the shell is a deliberately-lean
// static SPA with a fixed, tiny surface (a handful of tabs), and the single-origin server
// already falls any text/html navigation back to index.html (internal/webui/webui.go), so a
// deep link survives a hard refresh with no client-router library and no per-host rewrite rules.
//
// The view↔path VOCABULARY (which segment means which tab) lives in App.tsx, which owns the
// nav; this module stays a generic primitive: the live pathname plus a navigate().

// normalize collapses a path to a canonical, slash-leading, no-trailing-slash form so
// "/chat/", "/chat", and "chat" all compare equal (and "" / "/" both mean the root).
export function normalize(p: string): string {
  if (!p || p === "/") return "/";
  let s = p.startsWith("/") ? p : "/" + p;
  if (s.length > 1 && s.endsWith("/")) s = s.slice(0, -1);
  return s;
}

function currentPath(): string {
  try {
    return normalize(window.location.pathname);
  } catch {
    return "/";
  }
}

// useLocationPath returns the live pathname and a navigate() that pushes (or replaces)
// history entries. A popstate (Back/Forward) re-reads window.location, so every view change
// — a click or a browser button — flows through one source of truth: the URL. navigate to
// the current path is a no-op on history (no duplicate entry) but still syncs local state.
export function useLocationPath(): [
  string,
  (path: string, opts?: { replace?: boolean }) => void,
] {
  const [path, setPath] = useState<string>(() => currentPath());

  useEffect(() => {
    const onPop = () => setPath(currentPath());
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);

  const navigate = useCallback((next: string, opts?: { replace?: boolean }) => {
    const target = normalize(next);
    if (target === currentPath()) {
      setPath(target);
      return;
    }
    try {
      if (opts?.replace) window.history.replaceState(null, "", target);
      else window.history.pushState(null, "", target);
    } catch {
      // history unavailable (e.g. a sandboxed frame); the in-memory view state below still
      // switches the view, it just won't be a shareable URL or a Back-button stop.
    }
    setPath(target);
  }, []);

  return [path, navigate];
}
