// Leaving a page that holds work the user would lose. Frame follows the hash
// to the page it names; a page that holds such work, the container editor,
// gives Frame a guard, which Frame asks before it follows the hash away.

import { createContext } from "svelte";

// Says whether to leave the page: at once when leaving loses nothing, and
// otherwise as the user answers.
export type LeaveGuard = () => boolean;

// Sets the guard of the page showing. Returns a function that takes it away,
// which the page calls as it goes.
export type GuardLeaving = (guard: LeaveGuard) => () => void;

export const [getGuardLeaving, setGuardLeaving] = createContext<GuardLeaving>();
