// The preview page: the real App, served by the fixtures instead of a
// daemon. `npm run preview:fixtures` serves it at /preview.html.
//   /preview.html                the Frame, logged in (then #/nodes,
//                                #/nodes/<id>, #/settings)
//   /preview.html?screen=open    the Frame of a cluster with no password
//   /preview.html?screen=setup   the setup form
//   /preview.html?screen=login   the login form

import { mount } from "svelte";
import App from "./App.svelte";
import { createClients } from "./lib/api";
import { fixtureTransport, type FixtureStart } from "./testing/fixtures";

const target = document.getElementById("app");
if (target === null) throw new Error("preview.html has no element with id app");

function start(screen: string | null): FixtureStart {
  switch (screen) {
    case null:
      return { setupNeeded: false, passwordSet: true, loggedIn: true };
    case "open":
      return { setupNeeded: false, passwordSet: false, loggedIn: false };
    case "setup":
      return { setupNeeded: true, passwordSet: true, loggedIn: false };
    case "login":
      return { setupNeeded: false, passwordSet: true, loggedIn: false };
    default:
      throw new Error(`preview: no screen "${screen}"; use ?screen=open, ?screen=setup, ?screen=login, or no screen`);
  }
}

const transport = fixtureTransport(start(new URLSearchParams(location.search).get("screen")));
mount(App, { target, props: { clients: createClients(transport) } });
