import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { ImageSchema, type ImagesServiceRemoveRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport } from "../testing/fixtures";
import RemoveImageDialog from "./RemoveImageDialog.svelte";

const IMAGE = create(ImageSchema, { repository: "team/app", tag: "1.0", digest: "sha256:1111", sizeBytes: 8_000_000n });

function props(remove: (req: ImagesServiceRemoveRequest) => object) {
  const { images } = createClients(fixtureTransport(undefined, { images: { remove } }));
  return { image: IMAGE, images, onclose: vi.fn(), onremoved: vi.fn() };
}

describe("RemoveImageDialog", () => {
  it("removes the tag once confirmed, and closes", async () => {
    const remove = vi.fn((_req: ImagesServiceRemoveRequest) => ({}));
    const p = props(remove);
    render(RemoveImageDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onclose).toHaveBeenCalled());
    expect(remove.mock.calls[0]?.[0]).toMatchObject({ repository: "team/app", tag: "1.0" });
    expect(p.onremoved).toHaveBeenCalled();
  });

  it("stays open, saying why, when the tag is gone already", async () => {
    const p = props(() => {
      throw new ConnectError("no image team/app:1.0", Code.NotFound);
    });
    render(RemoveImageDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "This image was removed already. (no image team/app:1.0)");
    expect(p.onclose).not.toHaveBeenCalled();
    expect(p.onremoved).not.toHaveBeenCalled();
  });
});
