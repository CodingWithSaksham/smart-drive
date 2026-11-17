import "./events.css";
import { useEffect, useRef, useState } from "react";
import { ApiError, getEvent, getSession, listMyPhotos, type Photo } from "../lib/api";
import { Link, navigate } from "../lib/nav";

export function EventPhotos({ id }: { id: string }) {
  const [photos, setPhotos] = useState<Photo[] | null>(null);
  const [name, setName] = useState("");
  const [error, setError] = useState("");
  const [open, setOpen] = useState<Photo | null>(null);
  const dialog = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    getEvent(id).then((e) => setName(e.name), () => {}); // the title is cosmetic; the photo list reports errors
    listMyPhotos(id)
      // A photo still processing (or failed) has nothing to show yet.
      .then((r) => setPhotos(r.photos.filter((p) => p.status === "completed" && p.url)))
      .catch((e: ApiError) =>
        e.status === 401 ? navigate("/#signin") : setError(e.status === 404 ? "This event isn't available to you." : e.message),
      );
  }, [id]);

  useEffect(() => {
    if (open) dialog.current?.showModal();
  }, [open]);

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
        {photos?.map((p) => (
          <button key={p.id} onClick={() => setOpen(p)} aria-label="Open photo">
            <img src={p.thumbnail_url ?? p.url} alt="" loading="lazy" />
          </button>
        ))}
      </div>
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
