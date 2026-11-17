import "./theme.css";
import { AuthCallback, AuthError } from "./AuthCallback";
import { EventPhotos } from "./EventPhotos";
import { Events } from "./Events";
import { Landing } from "./Landing";
import { Navbar } from "./Navbar";
import { usePath } from "./nav";

export function App() {
  const path = usePath();
  const event = path.match(/^\/events\/([^/]+)$/);

  return (
    <>
      <Navbar path={path} />
      {path === "/" ? <Landing />
        : path === "/events" ? <Events />
        : event ? <EventPhotos id={event[1]!} />
        : path === "/auth/callback" ? <AuthCallback />
        : path === "/auth/error" ? <AuthError />
        : <main className="page"><h1>Page not found</h1></main>}
    </>
  );
}
