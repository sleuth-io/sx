import React from "react";
import { createRoot } from "react-dom/client";
import App from "./App";
import "./style.css";
import { installWebBridge, isWeb } from "./web";

if (isWeb) installWebBridge();

const container = document.getElementById("root")!;
createRoot(container).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
