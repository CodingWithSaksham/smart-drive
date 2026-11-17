import "./events.css";
import { useEffect, useRef, useState } from "react";
import { ApiError, getSession, listMyPhotos, type Photo } from "./api";
import { Link, navigate } from "./nav";

export function EventPhotos({ id }: { id: string }) {
  const [photos, setPhotos] = useState<Photo[] | null>(null);
  const [error, setError] = useState("");
  const [open, setOpen] = useState<Photo | null>(null);
  const dialog = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    if (!getSession()) return navigate("/#signin");
    listMyPhotos(id)
      .then((r) => setPhotos(r.photos))
      .catch((e: ApiError) =>
        e.status === 401 ? navigate("/#signin") : setError(e.status === 404 ? "This event isn't available to you." : e.message),
      );
  }, [id]);

  useEffect(() => {
    if (open) dialog.current?.showModal();
  }, [open]);

  return (
    <main className="page">
      <Link to="/events" className="muted">← All events</Link>
      <h1>Your photos</h1>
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
      <dialog ref={dialog} onClose={() => setOpen(null)} onClick={(e) => e.target === dialog.current && dialog.current?.close()}>
        {open && <img src={open.url} alt="Photo from this event" />}
        <form method="dialog">
          {open && <a href={open.url} download target="_blank" rel="noreferrer">Download</a>}
          <button>Close</button>
        </form>
      </dialog>
    </main>
  );
}
