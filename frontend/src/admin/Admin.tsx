import { useEffect, useRef, useState, type ChangeEvent, type DragEvent } from "react";
import { ApiError, GOOGLE_SIGN_IN, api, getSession, listEvents, placePage, setSession, type EventItem } from "../lib/api";
import { RETURN_KEY } from "../pages/AuthCallback";
import { ACCEPTED_TYPES } from "../lib/limits";
import { uploadCover, uploadPhotos, type UploadItem } from "./upload";

type CoverRow = { name: string; state: "uploading" | "cover set" | "failed"; error?: string };
type Job = { id: number; eventName: string; cover?: CoverRow; items: UploadItem[] };

// Types for the formats the server takes, extensions for the rest: browsers report no type for HEIC, RAW and the like.
// Those are converted to JPEG in the browser before upload.
const accept = [...ACCEPTED_TYPES, ...".heic,.heif,.avif,.tif,.tiff,.bmp,.jxl,.jp2,.psd,.dng,.cr2,.cr3,.nef,.arw,.raf,.orf,.rw2".split(",")].join(",");

export function Admin() {
  if (location.pathname.replace(/\/+$/, "") !== "/admin") {
    return (
      <main>
        <h1>Page not found</h1>
        <p><a href="/admin">Back to events admin</a></p>
      </main>
    );
  }
  return <AdminHome />;
}

function AdminHome() {
  const [signedIn, setSignedIn] = useState(!!getSession());
  const [events, setEvents] = useState<EventItem[]>([]);
  const [total, setTotal] = useState(0);
  const [next, setNext] = useState(0); // the server offset consumed; rows shown can be fewer, since repeats are dropped
  const [reloading, setReloading] = useState(false); // Load more waits, so nothing is paged against rows about to be replaced
  const [paging, setPaging] = useState(false);
  const inFlight = useRef(false); // set synchronously, so a second click before the re-render is ignored
  const [name, setName] = useState("");
  const [cover, setCover] = useState<File | null>(null);
  const [files, setFiles] = useState<File[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const nextJob = useRef(0);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [confirming, setConfirming] = useState<string | null>(null);
  const [coverNote, setCoverNote] = useState<Record<string, string>>({});
  const [formKey, setFormKey] = useState(0); // remounts the file inputs to clear them

  const gen = useRef(0); // bumped on every reload; a response that started before the latest one is dropped

  const reload = () => {
    const g = ++gen.current;
    setReloading(true);
    inFlight.current = false;
    setPaging(false);
    return listEvents()
      .then((r) => gen.current === g && (setEvents(r.events), setTotal(r.total), setNext(r.events.length)))
      .catch((e: ApiError) => {
        if (gen.current !== g) return;
        if (e.status === 401) setSignedIn(false);
        else setError(e.message);
      })
      .finally(() => gen.current === g && setReloading(false));
  };

  const loadMore = () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setPaging(true);
    const g = gen.current;
    listEvents("", next)
      .then((r) => gen.current === g && (setEvents((cur) => placePage(cur, r.events, cur.length)), setTotal(r.total), setNext(next + r.events.length)))
      .catch((e: ApiError) => gen.current === g && (e.status === 401 ? setSignedIn(false) : setError(e.message)))
      .finally(() => gen.current === g && ((inFlight.current = false), setPaging(false)));
  };

  useEffect(() => {
    if (signedIn) void reload();
  }, [signedIn]);

  if (!signedIn) {
    const start = () => {
      try { sessionStorage.setItem(RETURN_KEY, "/admin"); } catch {}
      location.href = GOOGLE_SIGN_IN;
    };
    return (
      <main>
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

  // Not awaited by callers: uploads continue while the admin does something else.
  const startUpload = (ev: { id: string; name: string }, photos: File[], coverFile: File | null = null) => {
    const id = nextJob.current++;
    const items: UploadItem[] = photos.map((f, i) => ({ id: i, name: f.name, state: "queued" as const }));
    const patchJob = (fn: (job: Job) => Job) => setJobs((all) => all.map((job) => (job.id === id ? fn(job) : job)));
    setJobs((j) => [...j, { id, eventName: ev.name, items, cover: coverFile ? { name: coverFile.name, state: "uploading" } : undefined }]);
    void (async () => {
      if (coverFile) {
        // Caught here so a cover failure never stops the photos.
        const row = await uploadCover(ev.id, coverFile).then(
          () => ({ state: "cover set" as const }),
          (e: Error) => ({ state: "failed" as const, error: e.message }),
        );
        patchJob((job) => ({ ...job, cover: { name: coverFile.name, ...row } }));
      }
      await uploadPhotos(ev.id, photos, (i, patch) =>
        patchJob((job) => ({ ...job, items: job.items.map((it) => (it.id === i ? { ...it, ...patch } : it)) })),
      );
      void reload();
    })();
  };

  const create = async () => {
    setError("");
    if (!name.trim()) return setError("Enter an event name.");
    if (files.length === 0) return setError("Add at least one photo.");

    setBusy(true);
    try {
      const ev = await api<EventItem>("/api/events/v1/", { method: "POST", body: JSON.stringify({ name: name.trim() }) });
      startUpload(ev, files, cover);
      setName("");
      setCover(null);
      setFiles([]);
      setFormKey((k) => k + 1);
      void reload();
    } catch (e) {
      const err = e as ApiError;
      setError(err.status === 403 ? "Your account isn't an admin, so it can't create events." : err.status === 409 ? "An event with that name already exists." : err.message);
    } finally {
      setBusy(false);
    }
  };

  const addPhotos = (ev: EventItem, e: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(e.target.files ?? []);
    e.target.value = ""; // lets the same files be picked again after a failure
    if (picked.length > 0) startUpload(ev, picked);
  };

  const setEventCover = async (ev: EventItem, e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = ""; // lets the same file be picked again after a failure
    if (!file) return;
    const note = (text: string) => setCoverNote((n) => ({ ...n, [ev.id]: text }));
    note("Uploading cover…");
    try {
      await uploadCover(ev.id, file);
      note("Cover set");
      void reload();
    } catch (err) {
      note(`Cover failed: ${(err as Error).message}`);
    }
  };

  const remove = async (ev: EventItem) => {
    setConfirming(null);
    try {
      await api(`/api/events/v1/${ev.id}`, { method: "DELETE" });
      void reload();
    } catch (e) {
      setError((e as Error).message);
    }
  };

  return (
    <main>
      <header>
        <h1>Events admin</h1>
        <button onClick={() => { setSession(null); setSignedIn(false); }}>Sign out</button>
      </header>

      <section key={formKey}>
        <h2>Add event</h2>
        <label>
          Event name
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} maxLength={200} />
        </label>
        <label>
          Cover photo (optional)
          <input type="file" accept={accept} onChange={(e) => setCover(e.target.files?.[0] ?? null)} />
        </label>
        <div className="drop" onDrop={onDrop} onDragOver={(e) => e.preventDefault()}>
          <label>
            Photos — drop them here, or choose files. JPEG, PNG, WebP and GIF upload as they are; HEIC, AVIF, TIFF, RAW and other formats are converted to JPEG here first.
            <input type="file" multiple accept={accept} onChange={(e) => e.target.files && addFiles(e.target.files)} />
          </label>
          <p>{files.length} selected</p>
        </div>
        <button onClick={create} disabled={busy}>{busy ? "Creating…" : "Create event and upload"}</button>
        {error && <p role="alert" className="fail">{error}</p>}
      </section>

      {jobs.map((job) => {
        const done = job.items.filter((i) => i.state === "done").length;
        const failed = job.items.filter((i) => i.state === "failed").length;
        const skipped = job.items.filter((i) => i.state === "skipped").length;
        return (
          <section key={job.id}>
            <h2>Uploading to {job.eventName}</h2>
            <progress max={job.items.length} value={done + failed + skipped} aria-label={`Upload progress for ${job.eventName}`} />
            <p>{done} of {job.items.length} done · {failed} failed{skipped > 0 && ` · ${skipped} already uploaded`}</p>
            <div className="tablewrap">
              <table>
                <thead><tr><th>File</th><th>Status</th><th>Detail</th></tr></thead>
                <tbody>
                  {job.cover && (
                    <tr>
                      <td>{job.cover.name} (cover)</td>
                      <td className={job.cover.state === "failed" ? "fail" : undefined}>{job.cover.state}</td>
                      <td className="fail">{job.cover.error}</td>
                    </tr>
                  )}
                  {job.items.map((it) => (
                    <tr key={it.id}>
                      <td>{it.name}</td>
                      <td className={it.state === "failed" ? "fail" : undefined}>{it.state === "skipped" ? "Already uploaded" : it.state}</td>
                      <td className="fail">{it.error}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </section>
        );
      })}

      <section>
        <h2>Events</h2>
        {events.length === 0 && <p>No events yet.</p>}
        <ul>
          {events.map((ev) => (
            <li key={ev.id}>
              {ev.cover_url ? <img src={ev.cover_url} alt="" /> : <span className="nocover">none</span>}
              <span className="evname">{ev.name} ({ev.photo_count} photos)</span>
              <label className="inline">
                Add photos
                <input type="file" multiple accept={accept} aria-label={`Add photos to ${ev.name}`} onChange={(e) => addPhotos(ev, e)} />
              </label>
              <label className="inline">
                Set cover
                <input type="file" accept={accept} aria-label={`Set cover for ${ev.name}`} disabled={coverNote[ev.id] === "Uploading cover…"} onChange={(e) => setEventCover(ev, e)} />
              </label>
              {coverNote[ev.id] && <span role="status">{coverNote[ev.id]}</span>}
              {confirming === ev.id ? (
                <>
                  <button onClick={() => remove(ev)}>Confirm delete</button>
                  <button onClick={() => setConfirming(null)}>Cancel</button>
                </>
              ) : (
                <button onClick={() => setConfirming(ev.id)}>Delete</button>
              )}
            </li>
          ))}
        </ul>
        {!reloading && next < total && <button onClick={loadMore} disabled={paging}>Load more</button>}
      </section>
    </main>
  );
}
