// Copy and gallery images live here so they can be changed without touching components.
export const HERO_TITLE = "Your moments, found in an instant.";
export const HERO_SUBTITLE =
  "Sign in once, and every photo you appear in at a Saturnalia event is waiting for you.";

import adminoffice from "../assets/gallery/adminoffice.webp";
import differentblocks from "../assets/gallery/differentblocks.webp";
import elcbuilding from "../assets/gallery/elcbuilding.webp";
import hblock from "../assets/gallery/hblock.webp";
import hostel from "../assets/gallery/hostel.webp";
import library from "../assets/gallery/navanalandalibrary.webp";
import theatre from "../assets/gallery/openairtheatre.webp";
import skywalk from "../assets/gallery/skywalk.webp";
import skywalk2 from "../assets/gallery/skywalk-2.webp";
import sports from "../assets/gallery/sportscomplex.webp";

// Placeholder campus photos copied from saturnalia.in. Swap for real event photos.
// Hero background: a 13s slice of saturnalia.in's campus video, plus its first frame as the poster.
export { default as HERO_VIDEO } from "../assets/hero.mp4";
export { default as HERO_POSTER } from "../assets/hero-poster.jpg";

export const GALLERY_IMAGES: string[] = [
  theatre, skywalk, library, sports,
  hblock, skywalk2, elcbuilding, hostel, adminoffice, differentblocks,
];
