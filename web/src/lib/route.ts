// The Frame's pages, addressed by location.hash, so the server serves
// index.html at "/" and needs no fallback for deep links.

export type Route =
  | { page: "overview" }
  | { page: "nodes" }
  | { page: "node"; id: string }
  | { page: "settings" }
  | { page: "missing"; hash: string };

export function parseRoute(hash: string): Route {
  const path = hash.replace(/^#/, "");
  if (path === "" || path === "/") return { page: "overview" };
  if (path === "/nodes") return { page: "nodes" };
  if (path === "/settings") return { page: "settings" };
  const node = /^\/nodes\/([^/]+)$/.exec(path);
  if (node?.[1] !== undefined) {
    const id = decodedOrNull(node[1]);
    if (id !== null) return { page: "node", id };
  }
  return { page: "missing", hash };
}

// A hash is what the user typed or followed, so malformed escapes are a page
// that does not exist, not an error in the page.
function decodedOrNull(component: string): string | null {
  try {
    return decodeURIComponent(component);
  } catch (err) {
    if (err instanceof URIError) return null;
    throw err;
  }
}

export function nodeHref(id: string): string {
  return `#/nodes/${encodeURIComponent(id)}`;
}
