import "./events.css";
import { useEffect, useRef, useState } from "react";
import { ApiError, getSession, listEvents, type EventItem } from "../lib/api";
import { Link, navigate } from "../lib/nav";

export function Events() {
  const [events, setEvents] = useState<EventItem[] | null>(null);
  const [error, setError] = useState("");
  const [q, setQ] = useState("");

  const query = q.trim();
  const first = useRef(true);

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    // Debounced; the cleanup runs when the query changes, so an older response can't overwrite a newer one.
    let current = true;
    const timer = setTimeout(
      () =>
        listEvents(query)
          .then((r) => current && (setEvents(r.events), setError("")))
          .catch((e: ApiError) => current && (e.status === 401 ? navigate("/#signin") : setError(e.message))),
      first.current ? 0 : 300,
    );
    first.current = false;
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [query]);

  return (
    <main className="page">
      <div className="page-head">
        <div>
          <h1>Events</h1>
          <p className="muted">Open an event to see the photos you appear in.</p>
        </div>
        <label className="search">
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" strokeWidth="2" aria-hidden="true">
            <circle cx="11" cy="11" r="7" />
            <path d="m20 20-4-4" />
          </svg>
          <input
            type="search"
            placeholder="Search events"
            aria-label="Search events"
            value={q}
            onChange={(e) => setQ(e.target.value)}
          />
        </label>
      </div>
      {error && <p className="error" role="alert">{error}</p>}
      {!events && !error && <p className="notice">Loading events…</p>}
      {events?.length === 0 && (
        <p className="notice">
          {query ? `No events match "${query}".` : "No events with your photos yet. Check back after the next event."}
        </p>
      )}
      <div className="events">
        {events?.map((e) => (
          <Link key={e.id} className="event" to={`/events/${e.id}`}>
            <div className="cover">{e.cover_url && <img src={e.cover_url} alt="" loading="lazy" />}</div>
            <strong>{e.name}</strong>
            <span className="muted">{e.photo_count.toLocaleString("en-IN")} photo{e.photo_count === 1 ? "" : "s"}</span>
          </Link>
        ))}
      </div>
    </main>
  );
}
