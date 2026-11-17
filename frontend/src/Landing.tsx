import "./landing.css";
import { GALLERY_IMAGES, HERO_SUBTITLE, HERO_TITLE } from "./content";
import { GOOGLE_SIGN_IN, getSession } from "./api";
import { Link } from "./nav";
import emblem from "./assets/emblem.png";

const ROWS = 4;

// Each row gets the same images in a different order, doubled so the loop is seamless.
function row(i: number) {
  const n = GALLERY_IMAGES.length;
  const imgs = Array.from({ length: n }, (_, k) => GALLERY_IMAGES[(k * 3 + i * 2) % n]!);
  return [...imgs, ...imgs];
}

export function Landing() {
  const signedIn = !!getSession();
  return (
    <>
      <header className="hero">
        <div className="hero-copy">
          <img className="hero-emblem" src={emblem} alt="Saturnalia" />
          <h1>{HERO_TITLE}</h1>
          <p className="hero-sub">{HERO_SUBTITLE}</p>
          <Link className="glass-btn" to={signedIn ? "/events" : "/#signin"}>
            {signedIn ? "Find my photos" : "Get started"}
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
        <h2>Find every photo you're in</h2>
        <p>Sign in with Google. We match your face against event photos and show only the ones you appear in.</p>
        {signedIn ? (
          <Link className="glass-btn" to="/events">Go to events</Link>
        ) : (
          <a className="glass-btn" href={GOOGLE_SIGN_IN}>Continue with Google</a>
        )}
      </section>
    </>
  );
}
