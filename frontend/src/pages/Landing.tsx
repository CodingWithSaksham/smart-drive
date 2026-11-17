import "./landing.css";
import { useEffect, useState } from "react";
import { GALLERY_IMAGES, HERO_POSTER, HERO_SUBTITLE, HERO_TITLE, HERO_VIDEO } from "../lib/content";
import { GOOGLE_SIGN_IN, getSession } from "../lib/api";
import { Link } from "../lib/nav";
import emblem from "../assets/emblem.png";

const ROWS = 4;
const MOTION_OK = "(prefers-reduced-motion: no-preference)";

// Each row gets the same images in a different order, doubled so the loop is seamless.
function row(i: number) {
  const n = GALLERY_IMAGES.length;
  const imgs = Array.from({ length: n }, (_, k) => GALLERY_IMAGES[(k * 3 + i * 2) % n]!);
  return [...imgs, ...imgs];
}

export function Landing() {
  const signedIn = !!getSession();
  const [motion, setMotion] = useState(() => window.matchMedia?.(MOTION_OK).matches ?? false);
  useEffect(() => {
    const mq = window.matchMedia?.(MOTION_OK);
    const on = () => setMotion(mq.matches);
    mq?.addEventListener("change", on);
    return () => mq?.removeEventListener("change", on);
  }, []);
  return (
    <>
      <header className="hero">
        {motion ? (
          <video className="hero-media" src={HERO_VIDEO} poster={HERO_POSTER} autoPlay muted loop playsInline aria-hidden="true" />
        ) : (
          <img className="hero-media" src={HERO_POSTER} alt="" />
        )}
        <div className="hero-copy">
          <img className="hero-emblem" src={emblem} alt="Saturnalia" />
          <h1>{HERO_TITLE}</h1>
          <p className="hero-sub">{HERO_SUBTITLE}</p>
          <Link className="glass-btn" to={signedIn ? "/events" : "/#signin"}>
            Find my photos <span className="tri" aria-hidden="true" />
          </Link>
        </div>
        <div className="gallery" aria-hidden="true">
          {Array.from({ length: ROWS }, (_, i) => (
            <div className="gallery-row" key={i}>
              <div className="gallery-track">
                {row(i).map((src, k) => (
                  <img src={src} alt="" key={k} loading="lazy" />
                ))}
              </div>
            </div>
          ))}
        </div>
        <a className="scroll-cue" href="#signin">Scroll to sign in</a>
      </header>

      <section className="signin" id="signin">
        <h2>Every photo you're in, in one place</h2>
        <p>Sign in with Google. We match your face against the photos from each event and show you only the ones you appear in.</p>
        {signedIn ? (
          <Link className="glass-btn" to="/events">Go to events</Link>
        ) : (
          <a className="glass-btn" href={GOOGLE_SIGN_IN}><span className="g" aria-hidden="true" /> Continue with Google</a>
        )}
        <p className="fine">Nobody else sees your photos, and you never see theirs.</p>
      </section>
    </>
  );
}
