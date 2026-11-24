import { useEffect, useState } from "react";
import { ApiError, exchangeCode, getMyFace } from "../lib/api";
import { Link, navigate } from "../lib/nav";

const REASONS: Record<string, string> = {
  invalid_state: "The sign-in session expired. Start again.",
  no_code: "Google didn't return a sign-in code. Start again.",
  oauth_failed: "Google sign-in failed. Start again.",
};

// Where to go after sign-in: /admin when the sign-in began there.
export const RETURN_KEY = "sat.return";

export function AuthCallback() {
  const [error, setError] = useState("");
  useEffect(() => {
    const code = new URLSearchParams(location.search).get("code");
    if (!code) return setError(REASONS.no_code!);
    exchangeCode(code)
      .then(async () => {
        let to = "/events";
        try {
          to = sessionStorage.getItem(RETURN_KEY) ?? to;
          sessionStorage.removeItem(RETURN_KEY);
        } catch {}
        // Admin is a separate bundle, so leave the SPA with a full page load.
        if (to.startsWith("/admin")) return location.replace(to);
        // Only the service's own "not_registered" 404 sends a new user to register: a bare 404 can be an
        // unknown route, and any other failure must not block sign-in.
        const unregistered = await getMyFace().then(
          () => false,
          (e) => e instanceof ApiError && e.status === 404 && e.code === "not_registered",
        );
        // Replace, so Back doesn't return to the spent code.
        navigate(unregistered ? "/face" : to, { replace: true });
      })
      .catch((e: Error) => setError(e.message));
  }, []);

  return (
    <main className="page">
      <p className={error ? "error" : "notice"} role={error ? "alert" : "status"}>{error || "Signing you in…"}</p>
      {error && <Link to="/#signin">Back to sign in</Link>}
    </main>
  );
}

export function AuthError() {
  const reason = new URLSearchParams(location.search).get("reason") ?? "";
  return (
    <main className="page">
      <h1>Couldn't sign you in</h1>
      <p className="error" role="alert">{REASONS[reason] ?? "Something went wrong. Start again."}</p>
      <Link to="/#signin">Back to sign in</Link>
    </main>
  );
}
