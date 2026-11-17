import "./styles/theme.css";
import { AuthCallback, AuthError } from "./pages/AuthCallback";
import { FaceRegister } from "./pages/FaceRegister";
import { EventPhotos } from "./pages/EventPhotos";
import { Events } from "./pages/Events";
import { Landing } from "./pages/Landing";
import { Navbar } from "./components/Navbar";
import { NotFound } from "./pages/NotFound";
import { usePath } from "./lib/nav";

export function App() {
  const path = usePath().replace(/(.)\/+$/, "$1"); // "/events/" routes like "/events"
  const event = path.match(/^\/events\/([^/]+)$/);

  return (
    <>
      <Navbar path={path} />
      {path === "/" ? <Landing />
        : path === "/events" ? <Events />
        : event ? <EventPhotos key={event[1]} id={event[1]!} /> /* key: fresh state per event */
        : path === "/face" ? <FaceRegister />
        : path === "/auth/callback" ? <AuthCallback />
        : path === "/auth/error" ? <AuthError />
        : <NotFound />}
    </>
  );
}
