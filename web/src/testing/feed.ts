// A Watch stream that a test feeds by hand: messages, an end, or a failure.

type FeedItem<T> = { message: T } | { end: true } | { error: unknown };

// One Watch stream, fed by the test.
export class Feed<T> {
  #items: FeedItem<T>[] = [];
  #wake: (() => void) | null = null;
  aborted = false;

  push(m: T): void {
    this.#put({ message: m });
  }
  end(): void {
    this.#put({ end: true });
  }
  fail(error: unknown): void {
    this.#put({ error });
  }
  #put(item: FeedItem<T>): void {
    this.#items.push(item);
    this.#wake?.();
  }

  async *serve(signal: AbortSignal): AsyncGenerator<T> {
    signal.addEventListener("abort", () => {
      this.aborted = true;
      this.#wake?.();
    });
    for (;;) {
      while (this.#items.length === 0) {
        if (signal.aborted) return;
        await new Promise<void>((resolve) => (this.#wake = resolve));
      }
      const item = this.#items.shift();
      if (item === undefined || "end" in item) return;
      if ("error" in item) throw item.error;
      yield item.message;
    }
  }
}
