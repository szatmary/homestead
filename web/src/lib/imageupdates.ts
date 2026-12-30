// What the page says of a container's image: whether a newer one exists, as
// the last check found (public.proto, ImagesService.Check), and how its last
// UpdateImage or GoBack goes. Both come with the containers' view, so what is
// shown follows an update wherever it was asked for.

import { type Workload } from "../gen/homestead/v1/public_pb";
import { ImageChange_State, type ImageCheck, ImageCheck_State } from "../gen/homestead/v1/records_pb";

export interface Line {
  text: string;
  warn: boolean;
}

// The check found a newer image.
export function updateAvailable(w: Workload): boolean {
  return w.imageCheck?.state === ImageCheck_State.UPDATE_AVAILABLE;
}

// Nodes download an image for the container, which can't be asked for another.
export function downloading(w: Workload): boolean {
  return w.imageChange?.state === ImageChange_State.DOWNLOADING;
}

// The versions an update goes between, "1.2 → 1.3"; empty unless the images
// are labelled with both, and they differ.
export function versionsText(check: ImageCheck | undefined): string {
  if (check === undefined || check.version === "" || check.newVersion === "" || check.version === check.newVersion) return "";
  return `${check.version} → ${check.newVersion}`;
}

// What there is to do or to wait for: a download, or a change that failed and
// an update.
export function updateLines(w: Workload): Line[] {
  if (downloading(w)) return [{ text: "Downloading", warn: false }];
  const lines: Line[] = [];
  if (w.imageChange?.state === ImageChange_State.FAILED) {
    lines.push({ text: `Image not changed: ${w.imageChange.error}`, warn: true });
  }
  if (updateAvailable(w)) {
    lines.push({ text: `Update available ${versionsText(w.imageCheck)}`.trimEnd(), warn: false });
    // Why a version couldn't be read.
    if (w.imageCheck?.error) lines.push({ text: w.imageCheck.error, warn: true });
  }
  return lines;
}

// updateLines, and that the check found no update, or why it can't tell: for
// where a check has just run, as it may be out of date later. It says nothing
// of a check in one of the states leaveOut.
export function checkedLines(w: Workload, leaveOut: readonly ImageCheck_State[]): Line[] {
  const lines = updateLines(w);
  if (downloading(w) || w.imageCheck === undefined || leaveOut.includes(w.imageCheck.state)) return lines;
  if (w.imageCheck.state === ImageCheck_State.CURRENT) lines.push({ text: "Up to date", warn: false });
  if (w.imageCheck.state === ImageCheck_State.UNKNOWN) lines.push({ text: `Unknown: ${w.imageCheck.error}`, warn: true });
  return lines;
}
