import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { Admin } from "./Admin";

const elem = document.getElementById("root")!;
const app = (
  <StrictMode>
    <Admin />
  </StrictMode>
);

(import.meta.hot.data.root ??= createRoot(elem)).render(app);
