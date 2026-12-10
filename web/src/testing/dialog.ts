// What a browser does to a modal dialog, for the tests: jsdom has no Escape
// handling of its own.

// Escape: the browser fires a cancelable "cancel", then closes the dialog
// unless a listener refused. Returns whether the dialog refused.
export function pressEscape(dialog: HTMLElement): boolean {
  if (!(dialog instanceof HTMLDialogElement)) throw new Error("pressEscape: not a <dialog>");
  const cancel = new Event("cancel", { cancelable: true });
  dialog.dispatchEvent(cancel);
  if (!cancel.defaultPrevented) dialog.close();
  return cancel.defaultPrevented;
}

// A second Escape with no user activation since the first: Chrome closes the
// dialog without a cancelable "cancel", so no listener can refuse.
export function forceClose(dialog: HTMLElement): void {
  if (!(dialog instanceof HTMLDialogElement)) throw new Error("forceClose: not a <dialog>");
  dialog.close();
}

// A text matcher for a sentence of a dialog, whole: the node's name inside
// it is in a <bdi>, which getByText's own matching does not look across.
export function sentence(text: string): (content: string, el: Element | null) => boolean {
  return (_, el) => el?.tagName === "P" && el.textContent?.trim() === text;
}

// An answer the test gives when it chooses, to hold a call in flight.
export interface Held<T> {
  promise: Promise<T>;
  resolve(value: T): void;
  reject(error: unknown): void;
}

export function held<T>(): Held<T> {
  let resolve: ((value: T) => void) | undefined;
  let reject: ((error: unknown) => void) | undefined;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  if (resolve === undefined || reject === undefined) throw new Error("held: the Promise executor did not run");
  return { promise, resolve, reject };
}
