// The Frame's pages, addressed by location.hash, so the server serves
// index.html at "/" and needs no fallback for deep links.

type Route =
  | { page: "overview" }
  | { page: "nodes" }
  | { page: "node"; id: string }
  | { page: "workloads" }
  | { page: "workload"; name: string }
  | { page: "workload-new" }
  | { page: "images" }
  | { page: "image"; repository: string }
  | { page: "storage" }
  | { page: "doctor" }
  | { page: "settings" }
  | { page: "missing"; hash: string };

export function parseRoute(hash: string): Route {
  const path = hash.replace(/^#/, "");
  if (path === "" || path === "/") return { page: "overview" };
  if (path === "/nodes") return { page: "nodes" };
  if (path === "/images") return { page: "images" };
  if (path === "/storage") return { page: "storage" };
  if (path === "/doctor") return { page: "doctor" };
  if (path === "/settings") return { page: "settings" };
  if (path === "/containers") return { page: "workloads" };
  // No container is called "new" (public.proto, WorkloadsService), so this
  // path is never a container's.
  if (path === "/containers/new") return { page: "workload-new" };
  const node = /^\/nodes\/([^/]+)$/.exec(path);
  if (node?.[1] !== undefined) {
    const id = decodedOrNull(node[1]);
    if (id !== null) return { page: "node", id };
  }
  const workload = /^\/containers\/([^/]+)$/.exec(path);
  if (workload?.[1] !== undefined) {
    const name = decodedOrNull(workload[1]);
    if (name !== null) return { page: "workload", name };
  }
  const image = /^\/images\/([^/]+)$/.exec(path);
  if (image?.[1] !== undefined) {
    const repository = decodedOrNull(image[1]);
    if (repository !== null) return { page: "image", repository };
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

export function workloadHref(name: string): string {
  return `#/containers/${encodeURIComponent(name)}`;
}

// The page of an image: its history, and its recipe if it has one.
export function imageHref(repository: string): string {
  return `#/images/${encodeURIComponent(repository)}`;
}
