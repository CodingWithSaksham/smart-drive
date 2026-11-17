import "./events.css";
import { useEffect, useState } from "react";
import { ApiError, getSession, listEvents, type EventItem } from "./api";
import { Link, navigate } from "./nav";

export function Events() {
  const [events, setEvents] = useState<EventItem[] | null>(null);
  const [error, setError] = useState("");
  const [q, setQ] = useState("");

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    listEvents()
      .then((r) => setEvents(r.events))
      .catch((e: ApiError) => (e.status === 401 ? navigate("/#signin") : setError(e.message)));
  }, []);

  // The API has no search parameter, so filtering is client-side over the (max 100) listed events.
  const shown = events?.filter((e) => e.name.toLowerCase().includes(q.trim().toLowerCase()));

  return (
    <main className="page">
      <h1>Events</h1>
      <p className="muted">Open an event to see the photos you appear in.</p>
      <input
        className="search"
        type="search"
        placeholder="Search events"
        aria-label="Search events"
        value={q}
        onChange={(e) => setQ(e.target.value)}
      />
      {error && <p className="error" role="alert">{error}</p>}
      {!events && !error && <p className="notice">Loading events…</p>}
      {shown && shown.length === 0 && (
        <p className="notice">{q ? `No events match "${q}".` : "No events with your photos yet. Check back after the next event."}</p>
      )}
      <div className="grid">
        {shown?.map((e) => (
          <Link key={e.id} className="card" to={`/events/${e.id}`}>
            <div className="cover" />
            <div className="card-body">
              <strong>{e.name}</strong>
              <span className="muted">{e.photo_count} photos</span>
            </div>
          </Link>
        ))}
      </div>
    </main>
  );
}
