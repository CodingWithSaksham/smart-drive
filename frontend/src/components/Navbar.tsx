import { useState } from "react";
import { getSession } from "../lib/api";
import { Link } from "../lib/nav";
import emblem from "../assets/ti-logo.png";

export function Navbar({ path }: { path: string }) {
  const [open, setOpen] = useState(false);
  const session = getSession();
  const user = session?.user;
  const name = (user?.display_name ?? user?.name ?? user?.email ?? "").split(/[ @]/)[0];
  const active = (p: string) => path === p || (p !== "/" && path.startsWith(p));
  const current = (p: string) => ({ className: active(p) ? "active" : "", "aria-current": active(p) ? ("page" as const) : undefined });

  return (
    <nav className="navbar" aria-label="Primary" onKeyDown={(e) => e.key === "Escape" && setOpen(false)}>
      <svg className="navbar-shape" viewBox="0 0 1080 55" preserveAspectRatio="none" aria-hidden="true">
        <path d="M0 0H1080C1045 0 1024 8 1000 24C975 42 949 52 910 55H170C131 52 105 42 80 24C56 8 35 0 0 0Z" />
      </svg>
      <Link className="navbar-logo" to="/" aria-label="Home">
        <img src={emblem} alt="" />
      </Link>
      <button className="navbar-toggle" aria-label="Menu" aria-expanded={open} aria-controls="navbar-links" onClick={() => setOpen(!open)}>
        {open ? "✕" : "☰"}
      </button>
      <div id="navbar-links" className={`navbar-links${open ? " open" : ""}`} onClick={() => setOpen(false)}>
        <Link {...current("/")} to="/">Home</Link>
        <Link {...current("/events")} to="/events">Events</Link>
        {session && <Link {...current("/face")} to="/face">Your face</Link>}
        {user ? (
          <Link className="pill" to="/events">{name || "Account"}</Link>
        ) : (
          <Link className="pill" to="/#signin">Sign in</Link>
        )}
      </div>
    </nav>
  );
}
