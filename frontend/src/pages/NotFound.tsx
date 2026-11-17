import { useEffect } from "react";
import "./notfound.css";
import { Link } from "../lib/nav";

export function NotFound() {
  useEffect(() => {
    const prev = document.title;
    document.title = "Page not found · Saturnalia Photos";
    return () => { document.title = prev; };
  }, []);

  return (
    <main className="lost">
      <div className="lost-num" aria-hidden="true">404</div>
      <h1>We couldn't find that page</h1>
      <p className="muted">The link may be old, or the event may have been removed.</p>
      <Link className="glass-btn" to="/">Back home</Link>
    </main>
  );
}
