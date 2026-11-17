import "./events.css";
import { useEffect, useState, type ChangeEvent } from "react";
import { getSession, registerFace } from "../lib/api";
import { Link, navigate } from "../lib/nav";

const MESSAGES: Record<string, string> = {
  no_face_detected: "We couldn't find a face. Face the camera in good light.",
  multiple_faces_detected: "More than one face in the photo. Use a photo of just you.",
  image_too_large: "That photo is too large. Try a smaller one.",
  image_too_many_pixels: "That photo is too large. Try a smaller one.",
  unreadable_image: "We couldn't read that file. Use a JPEG or PNG.",
  unknown_image_size: "We couldn't read that file. Use a JPEG or PNG.",
  inference_failed: "Something went wrong on our side. Try again.",
  decoder_out_of_memory: "Something went wrong on our side. Try again.",
};

const TIPS = [
  "Just you in the frame",
  "Face the camera",
  "Good, even light",
  "No sunglasses, mask or hat",
  "Take glasses off if you can",
];

export function FaceRegister() {
  const [file, setFile] = useState<File | null>(null);
  const [preview, setPreview] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  // One object URL per pick; the cleanup revokes it on the next pick and on unmount.
  useEffect(() => {
    if (!file) return;
    const url = URL.createObjectURL(file);
    setPreview(url);
    return () => URL.revokeObjectURL(url);
  }, [file]);

  if (!getSession()) {
    return (
      <main className="page">
        <h1>Your face</h1>
        <p className="notice">Sign in to register your face.</p>
        <Link to="/#signin">Sign in</Link>
      </main>
    );
  }

  const pick = (e: ChangeEvent<HTMLInputElement>) => {
    setFile(e.target.files?.[0] ?? null);
    setError("");
  };
  const submit = async () => {
    if (!file) return;
    setBusy(true);
    setError("");
    try {
      await registerFace(file);
      navigate("/events");
    } catch (e) {
      const message = (e as Error).message;
      setError(MESSAGES[message] ?? message);
      setBusy(false);
    }
  };

  return (
    <main className="page">
      <h1>Your face</h1>
      <p className="muted">Add a photo of yourself so we can find you in event photos.</p>
      <ul>{TIPS.map((t) => <li key={t}>{t}</li>)}</ul>
      <label className="glass-btn file-pick">
        {file ? "Choose another photo" : "Take or choose a photo"}
        <input type="file" accept="image/jpeg,image/png" capture="user" onChange={pick} disabled={busy} />
      </label>
      {file && preview && <img className="face-preview" src={preview} alt="Preview of your photo" />}
      {file && <button className="glass-btn" onClick={submit} disabled={busy}>{busy ? "Registering…" : "Register my face"}</button>}
      {error && <p className="error" role="alert">{error}</p>}
    </main>
  );
}
