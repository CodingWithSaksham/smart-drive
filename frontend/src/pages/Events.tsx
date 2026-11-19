import "./events.css";
import { useEffect, useRef, useState } from "react";
import { ApiError, EVENTS_PAGE, getSession, listEvents, placePage, type EventItem } from "../lib/api";
import { Link, navigate } from "../lib/nav";

export function Events() {
  const [events, setEvents] = useState<EventItem[] | null>(null);
  const [error, setError] = useState("");
  const [total, setTotal] = useState(0);
  const [next, setNext] = useState(0); // the server offset consumed; rows shown can be fewer, since repeats are dropped
  const [paging, setPaging] = useState(false);
  const inFlight = useRef(false); // set synchronously, so a second click before the re-render is ignored
  const [q, setQ] = useState("");

  const query = q.trim();
  const first = useRef(true);
  const gen = useRef(0); // bumped on every query change; a response that started under an older value is dropped
  const refetched = useRef<Record<number, number>>({}); // page offset -> when its images were last refetched

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    const g = ++gen.current;
    // The old query's rows go, so nothing is paged against them while the new first page is pending.
    setEvents(null);
    inFlight.current = false;
    setPaging(false);
    refetched.current = {};
    const timer = setTimeout(
      () =>
        listEvents(query)
          .then((r) => gen.current === g && (setEvents(r.events), setTotal(r.total), setNext(r.events.length), setError("")))
          .catch((e: ApiError) => gen.current === g && (e.status === 401 ? navigate("/#signin") : setError(e.message))),
      first.current ? 0 : 300,
    );
    first.current = false;
    return () => clearTimeout(timer);
  }, [query]);

  const loadMore = () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setPaging(true);
    const g = gen.current;
    listEvents(query, next)
      .then((r) => gen.current === g && (setEvents((cur) => placePage(cur!, r.events, cur!.length)), setTotal(r.total), setNext(next + r.events.length)))
      .catch((e: ApiError) => gen.current === g && (e.status === 401 ? navigate("/#signin") : setError(e.message)))
      .finally(() => gen.current === g && ((inFlight.current = false), setPaging(false)));
  };

  // Image links are signed and expire, so a failed one gets its page's links refreshed (once a minute per page).
  const refresh = (i: number) => {
    const offset = Math.floor(i / EVENTS_PAGE) * EVENTS_PAGE;
    if (Date.now() - (refetched.current[offset] ?? 0) < 60_000) return;
    refetched.current[offset] = Date.now();
    const g = gen.current;
    listEvents(query, offset)
      .then((r) => gen.current === g && setEvents((cur) => cur && placePage(cur, r.events, offset, EVENTS_PAGE)))
      .catch(() => {});
  };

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
        {events?.map((e, i) => (
          <Link key={e.id} className="event" to={`/events/${e.id}`}>
            <div className="cover">{e.cover_url && <img src={e.cover_url} alt="" loading="lazy" onError={() => refresh(i)} />}</div>
            <strong>{e.name}</strong>
            <span className="muted">{e.photo_count.toLocaleString("en-IN")} photo{e.photo_count === 1 ? "" : "s"}</span>
          </Link>
        ))}
      </div>
      {events && next < total && <button onClick={loadMore} disabled={paging}>Load more</button>}
    </main>
  );
}
