import "./events.css";
import { useEffect, useRef, useState } from "react";
import { ApiError, PHOTOS_PAGE, getEvent, getSession, listMyPhotos, type Photo } from "../lib/api";
import { Link, navigate } from "../lib/nav";

export function EventPhotos({ id }: { id: string }) {
  const [rows, setRows] = useState<Photo[] | null>(null); // every row loaded, ready or not: "Load more" counts these against total
  const [total, setTotal] = useState(0);
  const [paging, setPaging] = useState(false);
  const inFlight = useRef(false); // set synchronously, so a second click before the re-render is ignored
  const [name, setName] = useState("");
  const [error, setError] = useState("");
  const [open, setOpen] = useState<Photo | null>(null);
  const dialog = useRef<HTMLDialogElement>(null);
  const live = useRef(id); // the event on screen; a late response for another one is dropped
  const refetched = useRef<Record<number, number>>({}); // page offset -> when its images were last refetched

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    getEvent(id).then((e) => setName(e.name), () => {}); // the title is cosmetic; the photo list reports errors
    live.current = id;
    refetched.current = {};
    listMyPhotos(id)
      .then((r) => (setRows(r.photos), setTotal(r.total)))
      .catch((e: ApiError) =>
        e.status === 401 ? navigate("/#signin") : setError(e.status === 404 ? "This event isn't available to you." : e.message),
      );
  }, [id]);

  useEffect(() => {
    if (open) dialog.current?.showModal();
  }, [open]);

  // A photo still processing (or failed) has nothing to show yet.
  const photos = rows && rows.filter((p) => p.status === "completed" && p.url);

  const loadMore = () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setPaging(true);
    listMyPhotos(id, rows!.length)
      .then((r) => live.current === id && (setRows((cur) => [...cur!, ...r.photos]), setTotal(r.total)))
      .catch((e: ApiError) => live.current === id && (e.status === 401 ? navigate("/#signin") : setError(e.message)))
      .finally(() => ((inFlight.current = false), setPaging(false)));
  };

  // Image links are signed and expire, so a failed one gets its page's links refreshed (once a minute per page).
  const refresh = (i: number) => {
    const offset = Math.floor(i / PHOTOS_PAGE) * PHOTOS_PAGE;
    if (Date.now() - (refetched.current[offset] ?? 0) < 60_000) return;
    refetched.current[offset] = Date.now();
    listMyPhotos(id, offset)
      .then((r) => live.current === id && setRows((cur) => cur && [...cur.slice(0, offset), ...r.photos, ...cur.slice(offset + PHOTOS_PAGE)]))
      .catch(() => {});
  };

  return (
    <main className="page">
      <Link to="/events" className="back muted">← All events</Link>
      <div className="page-head">
        <div>
          <h1>{name || "Your photos"}</h1>
          {photos && photos.length > 0 && (
            <p className="muted">
              You appear in {photos.length.toLocaleString("en-IN")} photo{photos.length === 1 ? "" : "s"} from this event.
            </p>
          )}
        </div>
      </div>
      {error && <p className="error" role="alert">{error}</p>}
      {!photos && !error && <p className="notice">Loading photos…</p>}
      {photos?.length === 0 && (
        <p className="notice">No photos of you here yet. Photos appear once processing finishes.</p>
      )}
      <div className="photos">
        {rows?.map((p, i) =>
          p.status === "completed" && p.url ? (
            <button key={p.id} onClick={() => setOpen(p)} aria-label="Open photo">
              <img src={p.thumbnail_url ?? p.url} alt="" loading="lazy" onError={() => refresh(i)} />
            </button>
          ) : null,
        )}
      </div>
      {rows && rows.length < total && <button onClick={loadMore} disabled={paging}>Load more</button>}
      <dialog
        ref={dialog}
        aria-label="Photo"
        onClose={() => setOpen(null)}
        onClick={(e) => e.target === dialog.current && dialog.current?.close()}
      >
        {open && <img src={open.url} alt="Photo from this event" />}
        <form method="dialog">
          {open && <a href={open.url} download target="_blank" rel="noreferrer">Download</a>}
          <button>Close</button>
        </form>
      </dialog>
    </main>
  );
}
