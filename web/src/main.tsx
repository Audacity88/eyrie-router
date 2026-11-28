import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { BrowserRouter } from "react-router-dom";
import "./index.css";
import App from "./App";
import { openPickerSession } from "./components/picker/session";

function render(sessionError?: string) {
  createRoot(document.getElementById("root")!).render(
    <StrictMode>
      {sessionError && <p role="alert">{sessionError}</p>}
      <BrowserRouter>
        <App />
      </BrowserRouter>
    </StrictMode>,
  );
}

// Finish the capability exchange before the UI can submit an approval.
void openPickerSession().then(() => render(), (error: Error) => render(error.message));
