// The built page: the App, talking to the daemon that served it.

import { createConnectTransport } from "@connectrpc/connect-web";
import { mount } from "svelte";
import App from "./App.svelte";
import { createClients } from "./lib/api";

const target = document.getElementById("app");
if (target === null) throw new Error("index.html has no element with id app");

// The page's one transport. The session cookie travels with every call; it
// is scoped to this origin, which is the daemon's.
const transport = createConnectTransport({
  baseUrl: location.origin,
  fetch: (input, init) => fetch(input, { ...init, credentials: "same-origin" }),
});

mount(App, { target, props: { clients: createClients(transport) } });
