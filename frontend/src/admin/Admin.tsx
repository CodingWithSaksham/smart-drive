import { useEffect, useState, type DragEvent } from "react";
import { ApiError, GOOGLE_SIGN_IN, api, getSession, listEvents, setSession, type EventItem } from "../api";
import { RETURN_KEY } from "../AuthCallback";
import { ACCEPTED_TYPES } from "../limits";
import { isAccepted, uploadPhotos, type UploadItem } from "./upload";

type Job = { eventName: string; items: UploadItem[] };

export function Admin() {
  const [signedIn, setSignedIn] = useState(!!getSession());
  const [events, setEvents] = useState<EventItem[]>([]);
  const [name, setName] = useState("");
  const [files, setFiles] = useState<File[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const reload = () =>
    listEvents()
      .then((r) => setEvents(r.events))
      .catch((e: ApiError) => {
        if (e.status === 401) setSignedIn(false);
        else setError(e.message);
      });

  useEffect(() => {
    if (signedIn) void reload();
  }, [signedIn]);

  if (!signedIn) {
    const start = () => {
      try { sessionStorage.setItem(RETURN_KEY, "/admin"); } catch {}
      location.href = GOOGLE_SIGN_IN;
    };
    return (
      <main style={page}>
        <h1>Events admin</h1>
        <button onClick={start}>Sign in with Google</button>
      </main>
    );
  }

  const addFiles = (list: FileList | File[]) => setFiles((f) => [...f, ...Array.from(list)]);
  const onDrop = (e: DragEvent) => {
    e.preventDefault();
    addFiles(e.dataTransfer.files);
  };

  const create = async () => {
    setError("");
    const accepted = files.filter(isAccepted);
    const rejected = files.filter((f) => !isAccepted(f));
    if (!name.trim()) return setError("Enter an event name.");
    if (accepted.length === 0) return setError("Add at least one JPEG, PNG, WebP or GIF photo.");

    setBusy(true);
    try {
      const ev = await api<EventItem>("/api/events/v1/", { method: "POST", body: JSON.stringify({ name: name.trim() }) });
      const items: UploadItem[] = [
        ...accepted.map((f, id) => ({ id, name: f.name, state: "queued" as const })),
        ...rejected.map((f, i) => ({
          id: accepted.length + i, name: f.name, state: "failed" as const,
          error: "Unsupported format. Convert HEIC, AVIF, TIFF or BMP to JPEG first.",
        })),
      ];
      const jobIndex = jobs.length;
      setJobs((j) => [...j, { eventName: ev.name, items }]);
      setName("");
      setFiles([]);
      void reload();
      // Not awaited: uploads continue while the admin creates another event.
      void uploadPhotos(ev.id, accepted, (i, patch) =>
        setJobs((all) =>
          all.map((job, k) => k === jobIndex ? { ...job, items: job.items.map((it) => (it.id === i ? { ...it, ...patch } : it)) } : job),
        ),
      ).then(reload);
    } catch (e) {
      const err = e as ApiError;
      setError(err.status === 403 ? "Your account isn't an admin, so it can't create events." : err.status === 409 ? "An event with that name already exists." : err.message);
    } finally {
      setBusy(false);
    }
  };

  const remove = async (ev: EventItem) => {
    if (!confirm(`Delete "${ev.name}" and all its photos?`)) return;
    try {
      await api(`/api/events/v1/${ev.id}`, { method: "DELETE" });
      void reload();
    } catch (e) {
      setError((e as Error).message);
    }
  };

  return (
    <main style={page}>
      <header style={{ display: "flex", justifyContent: "space-between" }}>
        <h1>Events admin</h1>
        <button onClick={() => { setSession(null); setSignedIn(false); }}>Sign out</button>
      </header>

      <section>
        <h2>Add event</h2>
        <label>
          Event name <input value={name} onChange={(e) => setName(e.target.value)} maxLength={200} />
        </label>
        <div onDrop={onDrop} onDragOver={(e) => e.preventDefault()} style={{ border: "2px dashed #888", padding: 24, margin: "12px 0" }}>
          <p>Drop photos here, or choose files. Accepted: JPEG, PNG, WebP, GIF.</p>
          <input type="file" multiple accept={ACCEPTED_TYPES.join(",")} onChange={(e) => e.target.files && addFiles(e.target.files)} />
          <p>{files.length} selected</p>
        </div>
        <button onClick={create} disabled={busy}>{busy ? "Creating…" : "Create event and upload"}</button>
        {error && <p role="alert" style={{ color: "#b00020" }}>{error}</p>}
      </section>

      {jobs.map((job, k) => (
        <section key={k}>
          <h2>Uploading to {job.eventName}</h2>
          <p>{job.items.filter((i) => i.state === "done").length} of {job.items.length} done</p>
          <table>
            <tbody>
              {job.items.map((it) => (
                <tr key={it.id}>
                  <td>{it.name}</td>
                  <td>{it.state}</td>
                  <td style={{ color: "#b00020" }}>{it.error}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>
      ))}

      <section>
        <h2>Events</h2>
        {events.length === 0 && <p>No events yet.</p>}
        <ul>
          {events.map((ev) => (
            <li key={ev.id}>
              {ev.name} ({ev.photo_count} photos) <button onClick={() => remove(ev)}>Delete</button>
            </li>
          ))}
        </ul>
      </section>
    </main>
  );
}

const page = { maxWidth: 800, margin: "0 auto", padding: 24, fontFamily: "system-ui, sans-serif", lineHeight: 1.5 } as const;
