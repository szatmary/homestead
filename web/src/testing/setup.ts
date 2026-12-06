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
