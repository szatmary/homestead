// jsdom has HTMLDialogElement but not its methods. These do what the page
// relies on: showModal opens the dialog, and close closes it and fires
// "close", as browsers do.
HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
  this.open = true;
};

HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement) {
  if (!this.open) return;
  this.open = false;
  this.dispatchEvent(new Event("close"));
};

// The tests' TextEncoder is Node's, whose bytes are not the jsdom window's
// Uint8Array, as a browser's always are: protobuf-es takes only the window's
// as bytes. This one gives the window's.
class WindowTextEncoder extends TextEncoder {
  override encode(input?: string): Uint8Array<ArrayBuffer> {
    return new Uint8Array(super.encode(input));
  }
}
globalThis.TextEncoder = WindowTextEncoder;
