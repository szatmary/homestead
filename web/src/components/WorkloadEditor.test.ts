import { create, toJsonString, type MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError, type Transport } from "@connectrpc/connect";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import HELLO_WORLD from "../../../examples/hello.container?raw";
import App from "../App.svelte";
import {
  NodeDeviceSchema,
  NetworkFolderSchema,
  WorkloadFieldsSchema,
  WorkloadSettingSchema,
  WorkloadsServiceWatchResponseSchema,
  type WorkloadFields,
  type WorkloadsServiceCreateRequest,
  type WorkloadsServiceFieldsFromFileRequest,
  type WorkloadsServiceFieldsFromFileResponseSchema,
  type WorkloadsServiceFileFromFieldsRequest,
  type WorkloadsServiceFileFromFieldsResponseSchema,
  type WorkloadsServiceImageFoldersRequest,
  type WorkloadsServiceUpdateRequest,
  type WorkloadsServiceWatchResponse,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { DeviceKind, Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { held, type Held } from "../testing/dialog";
import { Feed } from "../testing/feed";
import {
  ELIGIBLE_ID,
  fixtureDevices,
  fixtureSnapshot,
  fixtureTransport,
  LEADER_ID,
  REMOVED_ID,
  snapshotThenHold,
  UNKNOWN_ID,
  WORKER_ID,
  type FixtureOverrides,
} from "../testing/fixtures";
import { container, copiesOf, viewOf } from "../testing/workloads";

const { RUNNING } = WorkloadState;

type FieldsAnswer = MessageInitShape<typeof WorkloadsServiceFieldsFromFileResponseSchema>;

// Every unary call the page made, by the method's name, with its request as
// JSON. A Watch request is empty.
let sent: { method: string; json: string }[] = [];

// The transport, unchanged, except that it notes each unary call in sent.
function noting(inner: Transport): Transport {
  return {
    unary(method, signal, timeoutMs, header, input, contextValues) {
      sent.push({ method: method.name, json: toJsonString(method.input, create(method.input, input)) });
      return inner.unary(method, signal, timeoutMs, header, input, contextValues);
    },
    stream: (method, signal, timeoutMs, header, input, contextValues) =>
      inner.stream(method, signal, timeoutMs, header, input, contextValues),
  };
}

// Shows the editor at hash, with view as the first Watch message (none when
// undefined) and workloads and secrets answering its calls. Returns the
// Watch feed, for later views.
function renderEditor(
  hash: string,
  view: WorkloadsView | undefined,
  workloads: FixtureOverrides["workloads"] = {},
  nodes: FixtureOverrides["nodes"] = {},
  secrets: FixtureOverrides["secrets"] = {},
): Feed<WorkloadsServiceWatchResponse> {
  location.hash = hash;
  const feed = new Feed<WorkloadsServiceWatchResponse>();
  if (view !== undefined) feed.push(watchMessage(view));
  const transport = fixtureTransport(undefined, {
    nodes,
    workloads: { watch: (_req, ctx) => feed.serve(ctx.signal), ...workloads },
    secrets,
  });
  render(App, { props: { clients: createClients(noting(transport)) } });
  return feed;
}

function watchMessage(view: WorkloadsView): WorkloadsServiceWatchResponse {
  return create(WorkloadsServiceWatchResponseSchema, { view });
}

function fieldsWith(image: string): FieldsAnswer {
  return { fields: { image, allNodes: true, failover: Failover.MOVE } };
}

function tab(name: "Form" | "File"): HTMLElement {
  return screen.getByRole("tab", { name });
}

function fileBox(): HTMLTextAreaElement {
  return screen.getByRole("textbox", { name: "File" }) as HTMLTextAreaElement;
}

function imageBox(): HTMLInputElement {
  return screen.getByLabelText("Image") as HTMLInputElement;
}

function saveButton(): HTMLButtonElement {
  return screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
}

function copiesBox(): HTMLInputElement {
  return screen.getByLabelText("Number of copies") as HTMLInputElement;
}

async function typeFile(text: string): Promise<void> {
  await fireEvent.input(fileBox(), { target: { value: text } });
}

// Waits for every answer already given to reach the page: the fixture
// transport answers in promises alone, so one task is enough.
async function settled(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0));
}

const WHOAMI_FILE = "[Container]\nImage=traefik/whoami\n";

afterEach(() => {
  location.hash = "";
  sent = [];
});

describe("WorkloadEditor", () => {
  it("editing a field then opening File calls FileFromFields with the current file", async () => {
    const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({
      file: "[Container]\nImage=traefik/whoami:v2\n",
    }));
    renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])), {
      fileFromFields,
    });
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });
    await fireEvent.click(tab("File"));
    await vi.waitFor(() => expect(fileBox().value).toBe("[Container]\nImage=traefik/whoami:v2\n"));
    expect(fileFromFields).toHaveBeenCalledTimes(1);
    const req = fileFromFields.mock.calls[0]?.[0];
    expect(req?.fields?.image).toBe("traefik/whoami:v2");
    expect(req?.currentFile).toBe(WHOAMI_FILE);
  });

  it("typing in File then opening Form calls FieldsFromFile", async () => {
    const fieldsFromFile = vi.fn((_req: WorkloadsServiceFieldsFromFileRequest) => fieldsWith("nginx:1.27"));
    renderEditor("#/containers/new", viewOf(), { fieldsFromFile });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await typeFile("[Container]\nImage=nginx:1.27\n");
    await fireEvent.click(tab("Form"));
    await vi.waitFor(() => expect(imageBox().value).toBe("nginx:1.27"));
    expect(fieldsFromFile.mock.calls.map(([req]) => req.file)).toEqual(["[Container]\nImage=nginx:1.27\n"]);
  });

  it("a file with problems: Form says fix the file first; switching back keeps the text", async () => {
    const text = "[Container]\nImage=\n";
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => ({ problems: [{ line: 2, message: "Image= is empty" }, { line: 0, message: "no [Homestead]" }] }),
    });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await typeFile(text);
    await fireEvent.click(tab("Form"));
    expect(await screen.findByText("Fix the file first:")).toBeTruthy();
    expect(screen.getByText("line 2: Image= is empty")).toBeTruthy();
    expect(screen.getByText("no [Homestead]")).toBeTruthy();
    expect(screen.queryByLabelText("Image")).toBeNull();
    expect(saveButton().disabled).toBe(true);
    await fireEvent.click(tab("File"));
    expect(fileBox().value).toBe(text);
    expect(screen.getByText("line 2: Image= is empty")).toBeTruthy();
  });

  it("notes the lines Homestead ignores", async () => {
    const note =
      "After= is ignored: Homestead decides when containers start";
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => ({
        fields: { image: "nginx:1.27", allNodes: true, failover: Failover.MOVE },
        ignored: [{ line: 2, message: note }],
      }),
    });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await typeFile("[Unit]\nAfter=x.service\n[Container]\nImage=nginx:1.27\n");
    expect(await screen.findByText(`line 2: ${note}`)).toBeTruthy();
    expect(screen.getByText("Homestead ignores these lines:")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(saveButton().disabled).toBe(false);
    await fireEvent.click(tab("Form"));
    expect(screen.getByText(`line 2: ${note}`)).toBeTruthy();
  });

  it("ties the file's problems to the File box, in a region that announces them", async () => {
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => ({ problems: [{ line: 2, message: "Image= is empty" }] }),
    });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    const described = document.getElementById(fileBox().getAttribute("aria-describedby") ?? "");
    expect(described?.getAttribute("aria-live")).toBe("polite");
    expect(described?.textContent?.trim()).toBe("");
    await typeFile("[Container]\nImage=\n");
    await vi.waitFor(() => expect(described?.textContent).toContain("line 2: Image= is empty"));
  });

  it("an answer to an older conversion never overwrites newer input", async () => {
    const answers: Held<FieldsAnswer>[] = [];
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => {
        const answer = held<FieldsAnswer>();
        answers.push(answer);
        return answer.promise;
      },
    });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await typeFile("[Container]\nImage=one\n");
    await fireEvent.click(tab("Form"));
    await fireEvent.click(tab("File"));
    await typeFile("[Container]\nImage=two\n");
    await fireEvent.click(tab("Form"));
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    answers[1]?.resolve(fieldsWith("two"));
    await vi.waitFor(() => expect(imageBox().value).toBe("two"));
    answers[0]?.resolve(fieldsWith("one"));
    await settled();
    expect(imageBox().value).toBe("two");
    await fireEvent.click(tab("File"));
    expect(fileBox().value).toBe("[Container]\nImage=two\n");
  });

  it("lists the form's problems above it, and Save waits for them to be fixed", async () => {
    renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])), {
      fileFromFields: () => ({ problems: [{ line: 0, message: "a container needs an image" }] }),
    });
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    await fireEvent.input(imageBox(), { target: { value: "" } });
    await fireEvent.click(tab("File"));
    expect(await screen.findByText("The form has problems, so this file does not have its latest changes.")).toBeTruthy();
    expect(fileBox().value).toBe(WHOAMI_FILE);
    await fireEvent.click(tab("Form"));
    expect(screen.getByText("a container needs an image")).toBeTruthy();
    expect(saveButton().disabled).toBe(true);
  });

  it("Save from the form sends nothing when its fields have problems, even once the File tab shows", async () => {
    const answer = held<MessageInitShape<typeof WorkloadsServiceFileFromFieldsResponseSchema>>();
    const update = vi.fn((_req: WorkloadsServiceUpdateRequest) => ({ version: "v2" }));
    renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])), {
      fileFromFields: () => answer.promise,
      update,
    });
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    await fireEvent.input(imageBox(), { target: { value: "" } });
    await fireEvent.click(saveButton());
    await fireEvent.click(tab("File"));
    answer.resolve({ problems: [{ line: 0, message: "a container needs an image" }] });
    expect(await screen.findByText("The form has problems, so this file does not have its latest changes.")).toBeTruthy();
    await settled();
    expect(update).not.toHaveBeenCalled();
    expect(location.hash).toBe("#/containers/whoami");
    await fireEvent.click(tab("Form"));
    expect(screen.getByText("a container needs an image")).toBeTruthy();
  });

  it("stops saying the form has problems once a file has replaced the form", async () => {
    renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])), {
      fileFromFields: () => ({ problems: [{ line: 0, message: "a container needs an image" }] }),
      fieldsFromFile: () => ({ problems: [{ line: 1, message: "not a section" }] }),
    });
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    await fireEvent.input(imageBox(), { target: { value: "" } });
    await fireEvent.click(tab("File"));
    const note = "The form has problems, so this file does not have its latest changes.";
    expect(await screen.findByText(note)).toBeTruthy();
    await typeFile("broken");
    await fireEvent.click(tab("Form"));
    expect(await screen.findByText("Fix the file first:")).toBeTruthy();
    await fireEvent.click(tab("File"));
    expect(screen.getByText("line 1: not a section")).toBeTruthy();
    expect(screen.queryByText(note)).toBeNull();
  });

  it("Hello world template fills the File tab with the example", async () => {
    const fieldsFromFile = vi.fn((_req: WorkloadsServiceFieldsFromFileRequest) =>
      fieldsWith("docker.io/library/busybox:1.37"),
    );
    renderEditor("#/containers/new", viewOf(), { fieldsFromFile });
    await fireEvent.click(await screen.findByRole("button", { name: "Hello world" }));
    await vi.waitFor(() => expect(imageBox().value).toBe("docker.io/library/busybox:1.37"));
    expect(fieldsFromFile.mock.calls.map(([req]) => req.file)).toEqual([HELLO_WORLD]);
    await fireEvent.click(tab("File"));
    expect(fileBox().value).toBe(HELLO_WORLD);
    expect(HELLO_WORLD).toContain("Image=docker.io/library/busybox:1.37");
  });

  it("Hello world names the container hello, unless the user named it", async () => {
    renderEditor("#/containers/new", viewOf(), { fieldsFromFile: () => fieldsWith("docker.io/library/busybox:1.37") });
    const name = (await screen.findByLabelText("Name")) as HTMLInputElement;
    await fireEvent.click(screen.getByRole("button", { name: "Hello world" }));
    expect(name.value).toBe("hello");
    await fireEvent.input(name, { target: { value: "greeter" } });
    await fireEvent.click(screen.getByRole("button", { name: "Hello world" }));
    expect(name.value).toBe("greeter");
  });

  it("Blank starts again from empty fields", async () => {
    renderEditor("#/containers/new", viewOf(), { fieldsFromFile: () => fieldsWith("docker.io/library/busybox:1.37") });
    await fireEvent.click(await screen.findByRole("button", { name: "Hello world" }));
    await vi.waitFor(() => expect(imageBox().value).toBe("docker.io/library/busybox:1.37"));
    await fireEvent.click(screen.getByRole("button", { name: "Blank" }));
    expect(imageBox().value).toBe("");
    await fireEvent.click(tab("File"));
    expect(fileBox().value).toBe("");
  });

  it("dropping a .container file loads its text, and on New names the container after it", async () => {
    const fieldsFromFile = vi.fn((_req: WorkloadsServiceFieldsFromFileRequest) => fieldsWith("nginx"));
    renderEditor("#/containers/new", viewOf(), { fieldsFromFile });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    const dropped = new File(["[Container]\nImage=nginx\n"], "web.container");
    await fireEvent.drop(fileBox(), { dataTransfer: { files: [dropped] } });
    await vi.waitFor(() => expect(fileBox().value).toBe("[Container]\nImage=nginx\n"));
    expect((screen.getByLabelText("Name") as HTMLInputElement).value).toBe("web");
    await vi.waitFor(() => expect(fieldsFromFile).toHaveBeenCalledTimes(1));
  });

  it("refuses a dropped file that is not a .container file", async () => {
    renderEditor("#/containers/new", viewOf());
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await fireEvent.drop(fileBox(), { dataTransfer: { files: [new File(["x"], "notes.txt")] } });
    expect((await screen.findByRole("alert")).textContent).toBe("notes.txt is not a .container file.");
    expect(fileBox().value).toBe("");
  });

  it("Save on new calls Create with name and source, then shows the container page", async () => {
    const text = "[Homestead]\nCopies=all\n[Container]\nImage=nginx\n";
    let feed: Feed<WorkloadsServiceWatchResponse> | undefined;
    const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => {
      feed?.push(watchMessage(viewOf(container("web", "nginx", [RUNNING]))));
      return { version: "v1" };
    });
    feed = renderEditor("#/containers/new", viewOf(), { create: createCall });
    await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "web" } });
    await fireEvent.click(tab("File"));
    await typeFile(text);
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
    const req = createCall.mock.calls[0]?.[0];
    expect(req?.name).toBe("web");
    expect(req?.source?.source).toEqual({ case: "file", value: text });
    await vi.waitFor(() => expect(location.hash).toBe("#/containers/web"));
    expect(await screen.findByRole("heading", { level: 1, name: "web" })).toBeTruthy();
  });

  it("Save from the form stores the file the form made, with every setting only in the file", async () => {
    const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
    const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "the hello world, edited" }));
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => fieldsWith("docker.io/library/busybox:1.37"),
      fileFromFields,
      create: createCall,
    });
    await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "hello" } });
    await fireEvent.click(screen.getByRole("button", { name: "Hello world" }));
    await vi.waitFor(() => expect(imageBox().value).toBe("docker.io/library/busybox:1.37"));
    await fireEvent.input(imageBox(), { target: { value: "docker.io/library/busybox:1.36" } });
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
    expect(fileFromFields.mock.calls[0]?.[0].currentFile).toBe(HELLO_WORLD);
    expect(createCall.mock.calls[0]?.[0].source?.source).toEqual({ case: "file", value: "the hello world, edited" });
  });

  it("shows a refused Create's message", async () => {
    renderEditor("#/containers/new", viewOf(), {
      create: () => {
        throw new ConnectError('the name "Web" must be lowercase', Code.InvalidArgument);
      },
    });
    await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "Web" } });
    await fireEvent.click(tab("File"));
    await typeFile("[Container]\nImage=nginx\n");
    await fireEvent.click(saveButton());
    expect((await screen.findByRole("alert")).textContent).toBe(
      'The cluster refused the name or the definition. (the name "Web" must be lowercase)',
    );
    expect(location.hash).toBe("#/containers/new");
  });

  it("says a Create the secret store can't take can't save now, not that no leader is known", async () => {
    renderEditor("#/containers/new", viewOf(), {
      create: () => {
        throw new ConnectError("the secret store can't be reached now", Code.Unavailable);
      },
    });
    await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "app1" } });
    await fireEvent.click(tab("File"));
    await typeFile("[Container]\nImage=nginx\n");
    await fireEvent.click(saveButton());
    expect((await screen.findByRole("alert")).textContent).toBe("Can't save now. (the secret store can't be reached now)");
    expect(location.hash).toBe("#/containers/new");
  });

  describe("leaving with unsaved changes", () => {
    const question = "Leave without saving your changes?";

    // The editor for a new container, with text typed in its File tab.
    async function editedNew(): Promise<void> {
      renderEditor("#/containers/new", viewOf(), { fieldsFromFile: () => fieldsWith("nginx") });
      await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
      await typeFile("[Container]\nImage=nginx\n");
    }

    function beforeUnloadPrevented(): boolean {
      const event = new Event("beforeunload", { cancelable: true });
      dispatchEvent(event);
      return event.defaultPrevented;
    }

    it("asks first, and on No stays in the editor, its hash back", async () => {
      const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
      await editedNew();
      await fireEvent.click(screen.getByRole("link", { name: "← All containers" }));
      await vi.waitFor(() => expect(confirm).toHaveBeenCalledWith(question));
      expect(location.hash).toBe("#/containers/new");
      expect(screen.getByRole("heading", { level: 1, name: "New container" })).toBeTruthy();
      expect(fileBox().value).toBe("[Container]\nImage=nginx\n");
      confirm.mockRestore();
    });

    it("asks first, and on Yes leaves", async () => {
      const confirm = vi.spyOn(window, "confirm").mockReturnValue(true);
      await editedNew();
      await fireEvent.click(screen.getByRole("link", { name: "← All containers" }));
      expect(await screen.findByRole("heading", { level: 1, name: "Containers" })).toBeTruthy();
      expect(confirm).toHaveBeenCalledWith(question);
      expect(location.hash).toBe("#/containers");
      confirm.mockRestore();
    });

    it("asks nothing when nothing would be lost", async () => {
      const confirm = vi.spyOn(window, "confirm");
      renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])));
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      expect(beforeUnloadPrevented()).toBe(false);
      await fireEvent.click(screen.getByRole("link", { name: "← All containers" }));
      expect(await screen.findByRole("heading", { level: 1, name: "Containers" })).toBeTruthy();
      expect(confirm).not.toHaveBeenCalled();
      confirm.mockRestore();
    });

    it("asks first on a container's page too, once its definition is edited", async () => {
      const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
      renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])));
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });
      await fireEvent.click(screen.getByRole("link", { name: "← All containers" }));
      await vi.waitFor(() => expect(confirm).toHaveBeenCalledWith(question));
      expect(location.hash).toBe("#/containers/whoami");
      expect(imageBox().value).toBe("traefik/whoami:v2");
      confirm.mockRestore();
    });

    it("has the browser ask before the page itself is left", async () => {
      await editedNew();
      expect(beforeUnloadPrevented()).toBe(true);
    });
  });

  it("shows a failed conversion's error, and tries again", async () => {
    let failing = true;
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => {
        if (failing) throw new ConnectError("no leader is known", Code.Unavailable);
        return fieldsWith("nginx");
      },
    });
    await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
    await typeFile("[Container]\nImage=nginx\n");
    await fireEvent.click(tab("Form"));
    expect((await screen.findByRole("alert")).textContent).toMatch(/no leader is known/);
    failing = false;
    await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await vi.waitFor(() => expect(imageBox().value).toBe("nginx"));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  describe("secrets", () => {
    const IMAGE = "mediaserver/mediaserver";
    // A value the user types for a secret.
    const TYPED = "claim-8d2f";
    const encoded = (value: string) => new TextEncoder().encode(value);
    // What the page shows in place of a secret's stored value.
    const DOTS = "••••••••";
    const MEDIASERVER_FILE = `[Container]\nImage=${IMAGE}\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\n`;

    // FileFromFields as the server answers the fields these tests send: the
    // image, then a line for each variable, a Secret= line for one that names
    // a secret.
    function written(req: WorkloadsServiceFileFromFieldsRequest) {
      const fields = req.fields;
      if (fields === undefined) throw new Error("FileFromFields was sent no fields");
      const lines = ["[Container]", `Image=${fields.image}`];
      for (const e of fields.environment) {
        lines.push(e.secret === "" ? `Environment=${e.key}=${e.value}` : `Secret=${e.secret},type=env,target=${e.key}`);
      }
      return { file: `${lines.join("\n")}\n` };
    }

    // mediaserver, stored, its variable CLAIM_TOKEN taken from the secret
    // mediaserver/CLAIM_TOKEN.
    function mediaserver() {
      const fields = create(WorkloadFieldsSchema, {
        image: IMAGE,
        allNodes: true,
        failover: Failover.MOVE,
        environment: [{ key: "CLAIM_TOKEN", secret: "mediaserver/CLAIM_TOKEN" }],
      });
      return container("mediaserver", IMAGE, [RUNNING], { file: MEDIASERVER_FILE, fields });
    }

    function valueBox(i: number): HTMLInputElement {
      return screen.getByLabelText(`Variable ${i} value`) as HTMLInputElement;
    }

    function secretBox(i: number): HTMLInputElement {
      return screen.getByRole("checkbox", { name: `Variable ${i} secret` }) as HTMLInputElement;
    }

    function picker(i: number): HTMLSelectElement {
      return screen.getByLabelText(`Variable ${i} secret's name`) as HTMLSelectElement;
    }

    function choices(select: HTMLSelectElement): string[] {
      return Array.from(select.options, (o) => o.text);
    }

    // On the new container's editor, names it, enters the image, and adds
    // the variable key, Secret ticked.
    async function newSecret(name: string, key: string): Promise<void> {
      await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: name } });
      await fireEvent.input(imageBox(), { target: { value: IMAGE } });
      await fireEvent.click(screen.getByRole("button", { name: "Add a variable" }));
      await fireEvent.input(screen.getByLabelText("Variable 1 name"), { target: { value: key } });
      await fireEvent.click(secretBox(1));
    }

    it("says how to hide a value", async () => {
      renderEditor("#/containers/new", viewOf());
      expect(await screen.findByText("Tick Secret to hide a value.")).toBeTruthy();
    });

    it("turns a variable's value into a password field once Secret is ticked; Create stores the value as the secret the file names", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), { fileFromFields: written, create: createCall });
      await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "mediaserver" } });
      await fireEvent.input(imageBox(), { target: { value: IMAGE } });
      await fireEvent.click(screen.getByRole("button", { name: "Add a variable" }));
      await fireEvent.input(screen.getByLabelText("Variable 1 name"), { target: { value: "CLAIM_TOKEN" } });
      expect(secretBox(1).checked).toBe(false);
      expect(valueBox(1).type).toBe("text");
      await fireEvent.click(secretBox(1));
      expect(valueBox(1).type).toBe("password");
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
      const req = createCall.mock.calls[0]?.[0];
      expect(req?.source?.source).toEqual({ case: "file", value: MEDIASERVER_FILE });
      expect(req?.secretValues).toEqual({ "mediaserver/CLAIM_TOKEN": encoded(TYPED) });
    });

    it("names a new value's secret after the container's name as it is saved", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), { fileFromFields: written, create: createCall });
      await newSecret("videos", "CLAIM_TOKEN");
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "mediaserver" } });
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
      const req = createCall.mock.calls[0]?.[0];
      expect(req?.name).toBe("mediaserver");
      expect(req?.source?.source).toEqual({ case: "file", value: MEDIASERVER_FILE });
      expect(req?.secretValues).toEqual({ "mediaserver/CLAIM_TOKEN": encoded(TYPED) });
    });

    it("sends a value typed in no call but Create, through both tabs", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), {
        fileFromFields: written,
        fieldsFromFile: () => ({
          fields: { image: IMAGE, allNodes: true, failover: Failover.MOVE, environment: [{ key: "CLAIM_TOKEN", secret: "mediaserver/CLAIM_TOKEN" }] },
        }),
        create: createCall,
      });
      await newSecret("mediaserver", "CLAIM_TOKEN");
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileBox().value).toBe(MEDIASERVER_FILE));
      await typeFile(`# mediaserver\n${MEDIASERVER_FILE}`);
      await fireEvent.click(tab("Form"));
      await vi.waitFor(() => expect(picker(1).value).toBe("mediaserver/CLAIM_TOKEN"));
      expect(valueBox(1).value).toBe(TYPED);
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));

      expect(createCall.mock.calls[0]?.[0].secretValues).toEqual({ "mediaserver/CLAIM_TOKEN": encoded(TYPED) });
      const others = sent.filter((s) => s.method !== "Create");
      expect(others.map((s) => s.method)).toContain("FileFromFields");
      expect(others.map((s) => s.method)).toContain("FieldsFromFile");
      for (const s of others) expect(s.json).not.toContain(TYPED);
    });

    it("shows a saved secret as dots over an empty password field; Save keeps its value, and a value typed replaces it", async () => {
      const update = vi.fn((req: WorkloadsServiceUpdateRequest) => ({ version: req.version === "v1" ? "v2" : "v3" }));
      renderEditor("#/containers/mediaserver", viewOf(mediaserver()), { fileFromFields: written, update }, {}, {
        listNames: () => ({ names: ["immich-server/DB_PASSWORD", "mediaserver/CLAIM_TOKEN"] }),
      });
      await vi.waitFor(() => expect(valueBox(1).placeholder).toBe(DOTS));
      expect(secretBox(1).checked).toBe(true);
      expect(valueBox(1).type).toBe("password");
      expect(valueBox(1).value).toBe("");
      expect(picker(1).value).toBe("mediaserver/CLAIM_TOKEN");

      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      expect(update.mock.calls[0]?.[0].source?.source).toEqual({ case: "file", value: MEDIASERVER_FILE });
      expect(update.mock.calls[0]?.[0].secretValues).toEqual({});

      await vi.waitFor(() => expect(saveButton().disabled).toBe(false));
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(2));
      expect(update.mock.calls[1]?.[0].source?.source).toEqual({ case: "file", value: MEDIASERVER_FILE });
      expect(update.mock.calls[1]?.[0].secretValues).toEqual({ "mediaserver/CLAIM_TOKEN": encoded(TYPED) });
      await vi.waitFor(() => expect(valueBox(1).value).toBe(""));
      expect(valueBox(1).placeholder).toBe(DOTS);
    });

    it("shows a value saved as dots, once the cluster lists its secret", async () => {
      let names: string[] = [];
      const plain = container("mediaserver", IMAGE, [RUNNING]);
      renderEditor("#/containers/mediaserver", viewOf(plain), { fileFromFields: written, update: () => ({ version: "v2" }) }, {}, {
        listNames: () => ({ names }),
      });
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      await fireEvent.click(screen.getByRole("button", { name: "Add a variable" }));
      await fireEvent.input(screen.getByLabelText("Variable 1 name"), { target: { value: "CLAIM_TOKEN" } });
      await fireEvent.click(secretBox(1));
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      expect(valueBox(1).placeholder).toBe("");
      names = ["mediaserver/CLAIM_TOKEN"];
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(valueBox(1).placeholder).toBe(DOTS));
      expect(valueBox(1).value).toBe("");
      expect(picker(1).value).toBe("mediaserver/CLAIM_TOKEN");
    });

    it("shows dots on a new value whose secret exists already", async () => {
      renderEditor("#/containers/new", viewOf(), {}, {}, { listNames: () => ({ names: ["db/POSTGRES_PASSWORD"] }) });
      await newSecret("db", "POSTGRES_PASSWORD");
      await vi.waitFor(() => expect(valueBox(1).placeholder).toBe(DOTS));
      expect(picker(1).value).toBe("");
    });

    it("offers New value, then the cluster's secrets, on a ticked variable; one picked goes in the file, with no value", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), { fileFromFields: written, create: createCall }, {}, {
        listNames: () => ({ names: ["immich-server/DB_PASSWORD", "vpn/wireguard-key"] }),
      });
      await newSecret("immich-ml", "DB_PASSWORD");
      await vi.waitFor(() =>
        expect(choices(picker(1))).toEqual(["New value", "immich-server/DB_PASSWORD", "vpn/wireguard-key"]),
      );
      await fireEvent.change(picker(1), { target: { value: "immich-server/DB_PASSWORD" } });
      await vi.waitFor(() => expect(valueBox(1).placeholder).toBe(DOTS));
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
      const req = createCall.mock.calls[0]?.[0];
      expect(req?.source?.source).toEqual({
        case: "file",
        value: `[Container]\nImage=${IMAGE}\nSecret=immich-server/DB_PASSWORD,type=env,target=DB_PASSWORD\n`,
      });
      expect(req?.secretValues).toEqual({});
    });

    it("unticked, a saved secret's variable asks for a plain value", async () => {
      const fileFromFields = vi.fn(written);
      renderEditor("#/containers/mediaserver", viewOf(mediaserver()), { fileFromFields });
      await vi.waitFor(() => expect(secretBox(1).checked).toBe(true));
      await fireEvent.click(secretBox(1));
      expect(valueBox(1).type).toBe("text");
      expect(valueBox(1).value).toBe("");
      expect(screen.queryByLabelText("Variable 1 secret's name")).toBeNull();
      await fireEvent.input(valueBox(1), { target: { value: "claim-in-the-clear" } });
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalled());
      expect(fileFromFields.mock.lastCall?.[0].fields?.environment).toMatchObject([
        { key: "CLAIM_TOKEN", value: "claim-in-the-clear", secret: "" },
      ]);
    });

    it("clears a value typed for a secret once Secret is unticked", async () => {
      renderEditor("#/containers/new", viewOf());
      await newSecret("mediaserver", "CLAIM_TOKEN");
      await fireEvent.input(valueBox(1), { target: { value: TYPED } });
      await fireEvent.click(secretBox(1));
      expect(valueBox(1).type).toBe("text");
      expect(valueBox(1).value).toBe("");
    });

    it("shows a pasted file's secret that does not exist ticked, with an empty password field", async () => {
      renderEditor("#/containers/new", viewOf(), {
        fieldsFromFile: () => ({
          fields: { image: IMAGE, allNodes: true, failover: Failover.MOVE, environment: [{ key: "VPN_KEY", secret: "vpn/wireguard" }] },
        }),
      });
      await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
      await typeFile(`[Container]\nImage=${IMAGE}\nSecret=vpn/wireguard,type=env,target=VPN_KEY\n`);
      await fireEvent.click(tab("Form"));
      await vi.waitFor(() => expect(choices(picker(1))).toContain("immich-server/DB_PASSWORD"));
      expect(secretBox(1).checked).toBe(true);
      expect(picker(1).value).toBe("vpn/wireguard");
      expect(valueBox(1).type).toBe("password");
      expect(valueBox(1).value).toBe("");
      expect(valueBox(1).placeholder).toBe("");
    });

    it("says why the cluster's secrets could not be listed", async () => {
      renderEditor("#/containers/new", viewOf(), {}, {}, {
        listNames: () => {
          throw new ConnectError("no leader is known", Code.Unavailable);
        },
      });
      expect(await screen.findByText(/^Can't list the secrets: No leader is known/)).toBeTruthy();
    });
  });

  describe("secret files", () => {
    const KEY = "app1/etc/app/key";
    const BYTES = Uint8Array.of(0x61, 0x0d, 0x0a, 0x00, 0x62);

    // FileFromFields as the server answers the fields these tests send: the
    // image, then a line for each secret file.
    function written(req: WorkloadsServiceFileFromFieldsRequest) {
      const lines = ["[Container]", "Image=app1"];
      for (const f of req.fields?.secretFiles ?? []) {
        lines.push(`Secret=${f.secret},type=mount,target=${f.path},mode=${f.mode.toString(8).padStart(4, "0")}`);
      }
      return { file: `${lines.join("\n")}\n` };
    }

    function app1() {
      const fields = create(WorkloadFieldsSchema, {
        image: "app1",
        allNodes: true,
        failover: Failover.MOVE,
        secretFiles: [{ path: "/etc/app/key", secret: KEY, mode: 0o600 }],
      });
      return container("app1", "app1", [RUNNING], { fields });
    }

    function files(): HTMLElement {
      return screen.getByRole("group", { name: "Secret files" });
    }

    function box(label: string): HTMLInputElement {
      return screen.getByLabelText(label) as HTMLInputElement;
    }

    async function addFile(): Promise<void> {
      await fireEvent.click(await screen.findByRole("button", { name: "Add a file" }));
    }

    async function choose(i: number, file: File): Promise<void> {
      await fireEvent.change(box(`File ${i} upload`), { target: { files: [file] } });
    }

    it("is a section after Environment, with a button to add a file and how to set one", async () => {
      renderEditor("#/containers/new", viewOf());
      await screen.findByRole("button", { name: "Add a file" });
      const groups = screen.getAllByRole("group");
      const environment = screen.getByRole("group", { name: "Environment" });
      expect(groups[groups.indexOf(environment) + 1]).toBe(files());
      expect(within(files()).getByText("Upload a file to set it.")).toBeTruthy();
    });

    it("adds a row with an empty path, Mode 0400 and no file", async () => {
      renderEditor("#/containers/new", viewOf());
      await addFile();
      expect(box("File 1 path").value).toBe("");
      expect(box("File 1 mode").value).toBe("0400");
      expect(box("File 1 upload").files).toHaveLength(0);
      expect(files().textContent).not.toContain("••••••");
    });

    it("shows no dots for a new row with no path, though a secret is named like the container", async () => {
      renderEditor("#/containers/new", viewOf(), {}, {}, { listNames: () => ({ names: ["app1", "app1/etc/app/key"] }) });
      await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "app1" } });
      await addFile();
      // Dots on the row once it has a path say the names are listed.
      await fireEvent.input(box("File 1 path"), { target: { value: "/etc/app/key" } });
      await vi.waitFor(() => expect(files().textContent).toContain("••••••"));
      await fireEvent.input(box("File 1 path"), { target: { value: "" } });
      expect(files().textContent).not.toContain("••••••");
    });

    it("shows a chosen file's name and size, never its contents; Create sends its bytes exactly", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), { fileFromFields: written, create: createCall });
      await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "app1" } });
      await fireEvent.input(imageBox(), { target: { value: "app1" } });
      await addFile();
      await fireEvent.input(box("File 1 path"), { target: { value: "/etc/app/key" } });
      await choose(1, new File(["x".repeat(1200)], "key.pem"));
      expect(await within(files()).findByText("key.pem, 1.2 KB")).toBeTruthy();
      expect(files().textContent).not.toContain("xxx");
      await choose(1, new File([BYTES], "key.bin"));
      expect(await within(files()).findByText("key.bin, 5 B")).toBeTruthy();
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
      const req = createCall.mock.calls[0]?.[0];
      expect(req?.source?.source).toEqual({
        case: "file",
        value: `[Container]\nImage=app1\nSecret=${KEY},type=mount,target=/etc/app/key,mode=0400\n`,
      });
      expect(req?.secretValues).toEqual({ [KEY]: BYTES });
    });

    it("says a file over 64 KiB is, and does not keep it", async () => {
      const update = vi.fn((_req: WorkloadsServiceUpdateRequest) => ({ version: "v2" }));
      renderEditor("#/containers/app1", viewOf(app1()), { fileFromFields: written, update });
      await screen.findByLabelText("File 1 upload");
      await choose(1, new File(["x".repeat(65537)], "big.pem"));
      expect(await within(files()).findByText("over 64 KiB")).toBeTruthy();
      expect(files().textContent).not.toContain("big.pem");
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      expect(update.mock.calls[0]?.[0].secretValues).toEqual({});

      await choose(1, new File(["x".repeat(65536)], "full.pem"));
      expect(await within(files()).findByText("full.pem, 66 KB")).toBeTruthy();
      expect(within(files()).queryByText("over 64 KiB")).toBeNull();
    });

    it("shows a saved row as dots, and Remove takes it out", async () => {
      renderEditor("#/containers/app1", viewOf(app1()), {}, {}, { listNames: () => ({ names: [KEY] }) });
      await vi.waitFor(() => expect(files().textContent).toContain("••••••"));
      expect(box("File 1 path").value).toBe("/etc/app/key");
      expect(box("File 1 mode").value).toBe("0600");
      await fireEvent.click(screen.getByRole("button", { name: "Remove file 1" }));
      expect(screen.queryByLabelText("File 1 path")).toBeNull();
    });
  });

  it("adds and removes ports and variables", async () => {
    const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
    renderEditor("#/containers/new", viewOf(), { fileFromFields });
    await fireEvent.input(await screen.findByLabelText("Image"), { target: { value: "nginx" } });
    await fireEvent.click(screen.getByRole("button", { name: "Add a port" }));
    await fireEvent.input(screen.getByLabelText("Port 1 on the node"), { target: { value: "8080" } });
    await fireEvent.input(screen.getByLabelText("Port 1 in the container"), { target: { value: "80" } });
    await fireEvent.change(screen.getByLabelText("Port 1 protocol"), { target: { value: "udp" } });
    await fireEvent.click(screen.getByRole("button", { name: "Add a variable" }));
    await fireEvent.click(screen.getByRole("button", { name: "Add a variable" }));
    await fireEvent.input(screen.getByLabelText("Variable 1 name"), { target: { value: "GONE" } });
    await fireEvent.input(screen.getByLabelText("Variable 2 name"), { target: { value: "MODE" } });
    await fireEvent.input(screen.getByLabelText("Variable 2 value"), { target: { value: "a b" } });
    await fireEvent.click(screen.getByRole("button", { name: "Remove variable 1" }));
    await fireEvent.click(tab("File"));
    await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
    expect(fileFromFields.mock.calls[0]?.[0].fields).toMatchObject({
      image: "nginx",
      ports: [{ host: 8080, container: 80, protocol: "udp" }],
      environment: [{ key: "MODE", value: "a b" }],
    });
  });

  describe("where it runs", () => {
    const IMAGE = "docker.io/traefik/whoami:v1.10";

    // The editor of whoami, a container with fields, and with the IDs of its
    // node list that the leader found removed, whose FileFromFields the
    // returned mock answers.
    async function editing(fields: WorkloadFields, removedNodes: string[] = []) {
      const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
      renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes })), {
        fileFromFields,
      });
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      return fileFromFields;
    }

    // The fields the form sends, once the File tab shows.
    async function sent(fileFromFields: ReturnType<typeof vi.fn>): Promise<WorkloadFields | undefined> {
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
      return (fileFromFields.mock.calls[0]?.[0] as WorkloadsServiceFileFromFieldsRequest).fields;
    }

    // A choice of Copies, or of what a copy does when its node goes away.
    function radio(name: "A number" | "Every node" | "Move to another node" | "Wait for it"): HTMLInputElement {
      return screen.getByRole("radio", { name }) as HTMLInputElement;
    }

    function nodeList(): HTMLElement {
      return screen.getByRole("group", { name: "Only on these nodes" });
    }

    function nodeBox(name: string): HTMLInputElement {
      return within(nodeList()).getByRole("checkbox", { name }) as HTMLInputElement;
    }

    it("Copies is a number, and If its node goes away says whether a copy waits or moves", async () => {
      const fileFromFields = await editing(copiesOf(IMAGE, 2));
      expect(radio("A number").checked).toBe(true);
      expect(copiesBox().value).toBe("2");
      const failover = within(screen.getByRole("group", { name: "If its node goes away" }));
      expect(failover.getAllByRole("radio")).toHaveLength(2);
      expect(failover.getByRole("radio", { name: "Move to another node" })).toBeTruthy();
      expect(failover.getByRole("radio", { name: "Wait for it" })).toBeTruthy();
      expect(radio("Move to another node").checked).toBe(true);
      await fireEvent.input(copiesBox(), { target: { value: "3" } });
      await fireEvent.click(radio("Wait for it"));
      expect(await sent(fileFromFields)).toMatchObject({ copies: 3, allNodes: false, failover: Failover.STAY });
    });

    it("Keep logs is off until it is ticked, and on where the file has it", async () => {
      const box = () => screen.getByRole("checkbox", { name: "Keep logs" }) as HTMLInputElement;
      const fileFromFields = await editing(copiesOf(IMAGE, 1));
      expect(box().checked).toBe(false);
      await fireEvent.click(box());
      expect(await sent(fileFromFields)).toMatchObject({ keepLogs: true });
      cleanup();
      const again = await editing(create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, keepLogs: true }));
      expect(box().checked).toBe(true);
      await fireEvent.click(box());
      expect(await sent(again)).toMatchObject({ keepLogs: false });
    });

    it("Group is a field, and a container in one can't go on every node", async () => {
      const box = () => screen.getByRole("textbox", { name: "Group" }) as HTMLInputElement;
      const fileFromFields = await editing(create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, group: "apps" }));
      expect(box().value).toBe("apps");
      expect(radio("Every node").disabled).toBe(true);
      await fireEvent.input(box(), { target: { value: "other" } });
      expect(await sent(fileFromFields)).toMatchObject({ group: "other" });
    });

    it("Copies may be every node instead, which has no number and no If its node goes away", async () => {
      const fileFromFields = await editing(copiesOf(IMAGE, 2, Failover.STAY));
      await fireEvent.click(radio("Every node"));
      expect(radio("Every node").checked).toBe(true);
      expect(copiesBox().disabled).toBe(true);
      // Only the number is disabled: the card stays a live choice. (jsdom does
      // not evaluate the CSS that would dim a disabled form's cards.)
      expect(radio("A number").disabled).toBe(false);
      expect(screen.queryByRole("group", { name: "If its node goes away" })).toBeNull();
      expect(await sent(fileFromFields)).toMatchObject({ copies: 0, allNodes: true, failover: Failover.UNSPECIFIED });
    });

    it("a container on every node shows every node chosen, and a number to choose from 1 that moves", async () => {
      const fileFromFields = await editing(create(WorkloadFieldsSchema, { image: IMAGE, allNodes: true, failover: Failover.MOVE }));
      expect(radio("Every node").checked).toBe(true);
      expect(screen.queryByRole("group", { name: "If its node goes away" })).toBeNull();
      await fireEvent.click(radio("A number"));
      expect(copiesBox().disabled).toBe(false);
      expect(copiesBox().value).toBe("1");
      expect(radio("Move to another node").checked).toBe(true);
      expect(await sent(fileFromFields)).toMatchObject({ copies: 1, allNodes: false, failover: Failover.MOVE });
    });

    it("Only on these nodes offers each approved node by name, none pending, and writes the checked ones' IDs", async () => {
      const fileFromFields = await editing(copiesOf(IMAGE, 1));
      const boxes = within(nodeList()).getAllByRole("checkbox") as HTMLInputElement[];
      expect(boxes.map((b) => b.labels?.[0]?.textContent?.replace(/\s+/g, " ").trim())).toEqual([
        "nuc-office linux/amd64",
        "pi-attic linux/arm64",
        "pi-garage linux/arm64",
      ]);
      expect(boxes.some((b) => b.checked)).toBe(false);
      await fireEvent.click(nodeBox("pi-garage"));
      await fireEvent.click(nodeBox("nuc-office"));
      expect(nodeBox("pi-garage").checked).toBe(true);
      expect((await sent(fileFromFields))?.nodes).toEqual([ELIGIBLE_ID, LEADER_ID]);
    });

    it("unchecking a node takes its ID out of the list", async () => {
      const fileFromFields = await editing(
        create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, nodes: [LEADER_ID, WORKER_ID] }),
      );
      expect(nodeBox("nuc-office").checked).toBe(true);
      expect(nodeBox("pi-attic").checked).toBe(true);
      expect(nodeBox("pi-garage").checked).toBe(false);
      await fireEvent.click(nodeBox("nuc-office"));
      expect((await sent(fileFromFields))?.nodes).toEqual([WORKER_ID]);
    });

    it("shows a node of the list the leader found removed by the start of its ID, and unchecking it takes it out", async () => {
      const fileFromFields = await editing(
        create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, nodes: [WORKER_ID, REMOVED_ID] }),
        [REMOVED_ID],
      );
      const removed = nodeBox("removed node 5e0c93d1…");
      expect(removed.checked).toBe(true);
      expect(nodeBox("pi-attic").checked).toBe(true);
      await fireEvent.click(removed);
      expect(within(nodeList()).queryByRole("checkbox", { name: "removed node 5e0c93d1…" })).toBeNull();
      expect((await sent(fileFromFields))?.nodes).toEqual([WORKER_ID]);
    });

    it("shows an ID of the list it cannot name by its start, without calling it removed, and unchecking it takes it out", async () => {
      const fileFromFields = await editing(
        create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, nodes: [WORKER_ID, UNKNOWN_ID] }),
      );
      const unknown = nodeBox("node 0a1b2c3d…");
      expect(unknown.checked).toBe(true);
      expect(within(nodeList()).queryByText(/removed/)).toBeNull();
      await fireEvent.click(unknown);
      expect(within(nodeList()).queryByRole("checkbox", { name: "node 0a1b2c3d…" })).toBeNull();
      expect((await sent(fileFromFields))?.nodes).toEqual([WORKER_ID]);
    });

    describe("a node that can't run it", () => {
      // The fixture cluster's nodes, with pi-garage a Mac, and the leader,
      // nuc-office, with gpu plugged in and tuner shared but unplugged.
      function cluster(): FixtureOverrides["nodes"] {
        const snapshot = fixtureSnapshot();
        for (const node of snapshot.nodes) {
          if (node.id === ELIGIBLE_ID && node.facts) node.facts.os = "darwin";
          if (node.id === LEADER_ID) node.devices = fixtureDevices();
        }
        return { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) };
      }

      // The editor of whoami, using devices, limited to the nodes listed,
      // whose FileFromFields the returned mock answers.
      async function editingOn(devices: string[], listed: string[] = []) {
        const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
        const fields = create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, devices, nodes: listed });
        renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING], { fields })), { fileFromFields }, cluster());
        await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
        return fileFromFields;
      }

      // A node's chip as it reads: its name, its platform, and why it can't
      // run the container, if so.
      function chip(name: string): string | undefined {
        return nodeBox(name).labels?.[0]?.textContent?.replace(/\s+/g, " ").trim();
      }

      it("says a Mac needs Linux, and does not let it be checked", async () => {
        await editingOn([]);
        expect(chip("pi-garage")).toBe("pi-garage darwin/arm64 needs Linux");
        expect(nodeBox("pi-garage").disabled).toBe(true);
        expect(chip("pi-attic")).toBe("pi-attic linux/arm64");
        expect(nodeBox("pi-attic").disabled).toBe(false);
      });

      it("says a node does not have a device the form uses, and does not let it be checked, as the form's devices change", async () => {
        await editingOn(["gpu"]);
        expect(chip("pi-attic")).toBe("pi-attic linux/arm64 no gpu");
        expect(nodeBox("pi-attic").disabled).toBe(true);
        expect(chip("nuc-office")).toBe("nuc-office linux/amd64");
        expect(nodeBox("nuc-office").disabled).toBe(false);
        expect(chip("pi-garage")).toBe("pi-garage darwin/arm64 needs Linux");
        const devices = within(screen.getByRole("group", { name: "Devices" }));
        await fireEvent.click(devices.getByRole("checkbox", { name: "tuner" }));
        expect(chip("nuc-office")).toBe("nuc-office linux/amd64 no tuner");
        expect(chip("pi-attic")).toBe("pi-attic linux/arm64 no gpu, tuner");
        await fireEvent.click(devices.getByRole("checkbox", { name: "gpu" }));
        await fireEvent.click(devices.getByRole("checkbox", { name: "tuner" }));
        expect(chip("pi-attic")).toBe("pi-attic linux/arm64");
        expect(nodeBox("pi-attic").disabled).toBe(false);
      });

      it("keeps a listed node that can't run it checked, saying why, until it is unchecked", async () => {
        const fileFromFields = await editingOn(["gpu"], [LEADER_ID, WORKER_ID]);
        expect(chip("pi-attic")).toBe("pi-attic linux/arm64 no gpu");
        expect(nodeBox("pi-attic").checked).toBe(true);
        expect(nodeBox("pi-attic").disabled).toBe(false);
        await fireEvent.click(nodeBox("pi-attic"));
        expect(nodeBox("pi-attic").checked).toBe(false);
        expect(nodeBox("pi-attic").disabled).toBe(true);
        expect((await sent(fileFromFields))?.nodes).toEqual([LEADER_ID]);
      });
    });
  });

  describe("devices", () => {
    const PGID_HINT = "linuxserver.io images: set PGID=1023";
    const EMPTY = "none: add one on its node's page";

    // A row of a device plugged in and shared as share.
    function plugged(share: string) {
      return create(NodeDeviceSchema, { share, device: { kind: DeviceKind.USB, name: share, path: `usb/${share}` } });
    }

    // The nodes of the fixture cluster, with the leader sharing gpu, and
    // tuner whose device is unplugged, the worker sharing zigbee, and
    // pi-garage sharing gpu too.
    function sharing(): FixtureOverrides["nodes"] {
      const snapshot = fixtureSnapshot();
      for (const node of snapshot.nodes) {
        if (node.id === LEADER_ID) node.devices = fixtureDevices();
        if (node.id === WORKER_ID) node.devices = [plugged("zigbee")];
        if (node.id === ELIGIBLE_ID) node.devices = [plugged("gpu")];
      }
      return { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) };
    }

    // The editor of whoami, naming devices, whose FileFromFields the returned
    // mock answers.
    async function editing(image: string, devices: string[], nodes: FixtureOverrides["nodes"] = sharing()) {
      const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
      const fields = create(WorkloadFieldsSchema, { image, copies: 1, failover: Failover.MOVE, devices });
      renderEditor("#/containers/whoami", viewOf(container("whoami", image, [RUNNING], { fields })), { fileFromFields }, nodes);
      await vi.waitFor(() => expect(imageBox().value).toBe(image));
      return fileFromFields;
    }

    function deviceGroup() {
      return within(screen.getByRole("group", { name: "Devices" }));
    }

    function deviceBoxes(): HTMLInputElement[] {
      return deviceGroup().queryAllByRole("checkbox") as HTMLInputElement[];
    }

    // Each device's chip as it reads: its name, then the nodes that have it.
    function chips(): (string | undefined)[] {
      return deviceBoxes().map((b) => b.labels?.[0]?.textContent?.replace(/\s+/g, " ").trim());
    }

    it("offers each name a node network folders, sorted, each with the nodes that have it plugged in", async () => {
      await editing("traefik/whoami", []);
      expect(chips()).toEqual(["gpu nuc-office, pi-garage", "tuner", "zigbee pi-attic"]);
      expect(deviceGroup().getByRole("checkbox", { name: "gpu" })).toBeTruthy();
      expect(deviceBoxes().some((b) => b.checked)).toBe(false);
      expect(screen.queryByText(/group 1023/)).toBeNull();
      expect(screen.queryByText(EMPTY)).toBeNull();
    });

    it("checks the names the container uses, even one no node network folders, and writes the ticked ones", async () => {
      const fileFromFields = await editing("traefik/whoami", ["gone"]);
      expect(chips()).toEqual(["gone", "gpu nuc-office, pi-garage", "tuner", "zigbee pi-attic"]);
      expect(deviceBoxes().map((b) => b.checked)).toEqual([true, false, false, false]);
      await fireEvent.click(deviceBoxes()[1] as HTMLInputElement);
      await fireEvent.click(deviceBoxes()[0] as HTMLInputElement);
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
      expect(fileFromFields.mock.calls[0]?.[0].fields?.devices).toEqual(["gpu"]);
    });

    it("says to set PGID for a linuxserver.io image once a box is ticked", async () => {
      await editing("lscr.io/linuxserver/mediaserver:latest", []);
      expect(screen.queryByText(PGID_HINT)).toBeNull();
      await fireEvent.click(deviceBoxes()[0] as HTMLInputElement);
      expect(screen.getByText(PGID_HINT)).toBeTruthy();
    });

    it("does not say it for any other image", async () => {
      await editing("docker.io/library/alpine:3.22", ["gpu"]);
      expect(deviceBoxes()[0]?.checked).toBe(true);
      expect(screen.queryByText(PGID_HINT)).toBeNull();
    });

    it("says to add one on its node's page when no node has any", async () => {
      await editing("traefik/whoami", [], {});
      expect(deviceBoxes()).toEqual([]);
      expect(screen.getByText(EMPTY)).toBeTruthy();
    });

    it("lists the server's refusal of devices with more than one copy", async () => {
      renderEditor(
        "#/containers/whoami",
        viewOf(container("whoami", "traefik/whoami", [RUNNING])),
        { fileFromFields: () => ({ problems: [{ line: 0, message: "Device= needs Copies=1" }] }) },
        sharing(),
      );
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      await fireEvent.click(deviceBoxes()[0] as HTMLInputElement);
      await fireEvent.click(tab("File"));
      await fireEvent.click(tab("Form"));
      expect(await screen.findByText("Device= needs Copies=1")).toBeTruthy();
    });
  });

  describe("folders", () => {
    const IMAGE = "docker.io/traefik/whoami:v1.10";
    const HINT = "Local: each node has its own";
    const MEDIA_ID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a";
    const MEDIA = create(NetworkFolderSchema, { id: MEDIA_ID, name: "Media", nodeId: LEADER_ID, nodeName: "nuc-office", path: "/srv/media" });

    function folderBox(n: number): HTMLInputElement {
      return screen.getByLabelText(`Folder ${n} in the container`) as HTMLInputElement;
    }

    it("shows the hint", async () => {
      renderEditor("#/containers/new", viewOf());
      expect(await screen.findByText(HINT)).toBeTruthy();
    });

    it("adds a folder, which the next file carries", async () => {
      const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
      renderEditor("#/containers/new", viewOf(), { fileFromFields });
      await fireEvent.input(await screen.findByLabelText("Image"), { target: { value: "nginx" } });
      await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
      await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
      await fireEvent.input(folderBox(1), { target: { value: "/data" } });
      await fireEvent.input(folderBox(2), { target: { value: "/gone" } });
      await fireEvent.click(screen.getByRole("button", { name: "Remove folder 2" }));
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
      expect(fileFromFields.mock.calls[0]?.[0].fields).toMatchObject({ local: ["/data"] });
    });

    it("waits for the view, whose network folders a folder may be kept on, before the new container's editor", async () => {
      const feed = renderEditor("#/containers/new", undefined);
      expect(await screen.findByText("Loading…")).toBeTruthy();
      expect(screen.queryByLabelText("Image")).toBeNull();
      const view = viewOf();
      view.networkFolders = [MEDIA];
      feed.push(watchMessage(view));
      await fireEvent.click(await screen.findByRole("button", { name: "Add a folder" }));
      const where = screen.getByLabelText("Folder 1 kept on") as HTMLSelectElement;
      expect([...where.options].map((o) => [o.text, o.disabled])).toEqual([
        ["Local", false],
        ["Network", false],
        ["Cluster", false],
      ]);
      expect(screen.queryByLabelText("Folder 1 network folder")).toBeNull();
    });

    it("offers Network greyed, with a way to add a network folder, while there is none", async () => {
      renderEditor("#/containers/new", viewOf());
      await fireEvent.click(await screen.findByRole("button", { name: "Add a folder" }));
      const where = screen.getByLabelText("Folder 1 kept on") as HTMLSelectElement;
      expect([...where.options].map((o) => [o.text, o.disabled])).toEqual([
        ["Local", false],
        ["Network", true],
        ["Cluster", false],
      ]);
      expect(screen.getByRole("link", { name: "Add a network folder in Storage" }).getAttribute("href")).toBe("#/storage");
    });

    it("keeps a folder on a network folder, which the next file carries", async () => {
      const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
      const view = viewOf();
      view.networkFolders = [MEDIA];
      renderEditor("#/containers/new", view, { fileFromFields });
      await fireEvent.input(await screen.findByLabelText("Image"), { target: { value: "nginx" } });
      await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
      expect(screen.queryByRole("link", { name: "Add a network folder in Storage" })).toBeNull();
      await fireEvent.input(folderBox(1), { target: { value: "/media" } });
      await fireEvent.change(screen.getByLabelText("Folder 1 kept on"), { target: { value: "network" } });
      expect((screen.getByLabelText("Folder 1 network folder") as HTMLSelectElement).value).toBe(MEDIA_ID);
      await fireEvent.click(tab("File"));
      await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
      expect(fileFromFields.mock.calls[0]?.[0].fields).toMatchObject({
        local: [],
        network: [{ networkFolderId: MEDIA_ID, path: "/media" }],
      });
    });

    describe("Read-only", () => {
      const PHOTOS_ID = "3c9e1f7a-5b2d-4e8f-a1c6-9d0b2e4f6a81";
      const PHOTOS = create(NetworkFolderSchema, {
        id: PHOTOS_ID,
        name: "Photos",
        nodeId: LEADER_ID,
        nodeName: "nuc-office",
        path: "/srv/photos",
        readOnly: true,
      });
      const MUSIC_ID = "8d2a6c4e-1f3b-4a5d-9e7c-0b1d3f5a7c92";
      const MUSIC = create(NetworkFolderSchema, {
        id: MUSIC_ID,
        name: "Music",
        nodeId: LEADER_ID,
        nodeName: "nuc-office",
        path: "/srv/music",
      });

      function where(): HTMLSelectElement {
        return screen.getByLabelText("Folder 1 kept on") as HTMLSelectElement;
      }

      // Keeps folder 1 on the network folder (the type Network, then the network folder), or
      // Local.
      async function keepOn(id: string): Promise<void> {
        if (id === "local") {
          await fireEvent.change(where(), { target: { value: "local" } });
          return;
        }
        if (where().value !== "network") {
          await fireEvent.change(where(), { target: { value: "network" } });
        }
        await fireEvent.change(screen.getByLabelText("Folder 1 network folder"), { target: { value: id } });
      }

      function readOnlyBox(): HTMLInputElement | null {
        return screen.queryByRole("checkbox", { name: "Folder 1 read-only" }) as HTMLInputElement | null;
      }

      // A new container's editor with one folder, at /media, Local; the
      // returned mock answers FileFromFields.
      async function oneFolder() {
        const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
        const view = viewOf();
        view.networkFolders = [MEDIA, PHOTOS, MUSIC];
        renderEditor("#/containers/new", view, { fileFromFields });
        await fireEvent.input(await screen.findByLabelText("Image"), { target: { value: "nginx" } });
        await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
        await fireEvent.input(folderBox(1), { target: { value: "/media" } });
        return fileFromFields;
      }

      it("is a box on a Network folder only", async () => {
        await oneFolder();
        expect(readOnlyBox()).toBeNull();
        await keepOn(MEDIA_ID);
        expect(readOnlyBox()?.checked).toBe(false);
        expect(readOnlyBox()?.disabled).toBe(false);
        await keepOn("local");
        expect(readOnlyBox()).toBeNull();
      });

      it("shows a Network folder's type apart from its network folder", async () => {
        await oneFolder();
        await keepOn(MUSIC_ID);
        expect(where().selectedOptions[0]?.text).toBe("Network");
        const networkFolder = screen.getByLabelText("Folder 1 network folder") as HTMLSelectElement;
        expect(networkFolder.selectedOptions[0]?.text).toBe("Music");
        expect([...networkFolder.options].map((o) => o.text)).toEqual(["Media", "Photos", "Music"]);
      });

      it("hides the network folder and clears read-only when the folder goes Local", async () => {
        await oneFolder();
        await keepOn(MEDIA_ID);
        await fireEvent.click(readOnlyBox() as HTMLInputElement);
        await keepOn("local");
        expect(screen.queryByLabelText("Folder 1 network folder")).toBeNull();
        expect(readOnlyBox()).toBeNull();
        await keepOn(MEDIA_ID);
        expect(readOnlyBox()?.checked).toBe(false);
      });

      it("picks the first network folder when the folder goes Network, and ticks a read-only one", async () => {
        const view = viewOf();
        view.networkFolders = [PHOTOS, MEDIA];
        renderEditor("#/containers/new", view);
        await fireEvent.click(await screen.findByRole("button", { name: "Add a folder" }));
        await fireEvent.change(where(), { target: { value: "network" } });
        expect((screen.getByLabelText("Folder 1 network folder") as HTMLSelectElement).value).toBe(PHOTOS_ID);
        expect(readOnlyBox()?.checked).toBe(true);
        expect(readOnlyBox()?.disabled).toBe(true);
      });

      it("ticked, keeps the folder read-only, which the next file carries", async () => {
        const fileFromFields = await oneFolder();
        await keepOn(MEDIA_ID);
        await fireEvent.click(readOnlyBox() as HTMLInputElement);
        await fireEvent.click(tab("File"));
        await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
        expect(fileFromFields.mock.calls[0]?.[0].fields?.network).toMatchObject([
          { networkFolderId: MEDIA_ID, path: "/media", readOnly: true },
        ]);
      });

      it("stays ticked from one writable network folder to another, and clears off the network folders", async () => {
        await oneFolder();
        await keepOn(MEDIA_ID);
        await fireEvent.click(readOnlyBox() as HTMLInputElement);
        await keepOn(MUSIC_ID);
        expect(readOnlyBox()?.checked).toBe(true);
        await keepOn("local");
        await keepOn(MEDIA_ID);
        expect(readOnlyBox()?.checked).toBe(false);
      });

      it("is checked and greyed on a read-only network folder, which adds nothing to the line", async () => {
        const fileFromFields = await oneFolder();
        await keepOn(MEDIA_ID);
        await fireEvent.click(readOnlyBox() as HTMLInputElement);
        await keepOn(PHOTOS_ID);
        expect(readOnlyBox()?.checked).toBe(true);
        expect(readOnlyBox()?.disabled).toBe(true);
        await fireEvent.click(tab("File"));
        await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
        expect(fileFromFields.mock.calls[0]?.[0].fields?.network).toMatchObject([
          { networkFolderId: PHOTOS_ID, path: "/media", readOnly: false },
        ]);
      });
    });

    describe("Cluster", () => {
      const ONE_COPY = "Cluster needs one copy";

      function where(n: number): HTMLSelectElement {
        return screen.getByLabelText(`Folder ${n} kept on`) as HTMLSelectElement;
      }

      function nodeBox(name: string): HTMLInputElement {
        const list = screen.getByRole("group", { name: "Only on these nodes" });
        return within(list).getByRole("checkbox", { name }) as HTMLInputElement;
      }

      // The editor of whoami, of copies copies on the nodes listed, with
      // fields' folders, whose FileFromFields the returned mock answers as
      // the server does: with Check's problem for Cluster folders of a
      // container of more than one copy (TestCheckFieldsCluster). pi-garage
      // is a Mac.
      async function editing(listed: string[], folders: MessageInitShape<typeof WorkloadFieldsSchema> = {}, copies = 1) {
        const snapshot = fixtureSnapshot();
        for (const node of snapshot.nodes) {
          if (node.id === ELIGIBLE_ID && node.facts) node.facts.os = "darwin";
        }
        const fileFromFields = vi.fn((req: WorkloadsServiceFileFromFieldsRequest) => {
          const fields = req.fields;
          if (fields !== undefined && fields.cluster.length > 0 && (fields.allNodes || fields.copies !== 1)) {
            return { problems: [{ message: ONE_COPY }] };
          }
          return { file: "made" };
        });
        const fields = create(WorkloadFieldsSchema, { image: IMAGE, copies, failover: Failover.MOVE, nodes: listed, ...folders });
        renderEditor(
          "#/containers/whoami",
          viewOf(container("whoami", IMAGE, [RUNNING], { fields })),
          { fileFromFields },
          { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) },
        );
        await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
        return fileFromFields;
      }

      it("is a third choice beside Local and Network, which the next file carries", async () => {
        const fileFromFields = await editing([LEADER_ID, WORKER_ID]);
        await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
        expect([...where(1).options].map((o) => [o.text, o.disabled])).toEqual([
          ["Local", false],
          ["Network", true],
          ["Cluster", false],
        ]);
        expect(screen.getByText("Cluster: one folder, kept by the cluster")).toBeTruthy();
        await fireEvent.input(folderBox(1), { target: { value: "/config" } });
        await fireEvent.change(where(1), { target: { value: "cluster" } });
        expect(screen.queryByLabelText("Folder 1 in the network folder")).toBeNull();
        await fireEvent.click(tab("File"));
        await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
        expect(fileFromFields.mock.calls[0]?.[0].fields).toMatchObject({ local: [], network: [], cluster: ["/config"] });
      });

      it("is open with one node listed", async () => {
        await editing([WORKER_ID]);
        await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
        expect(where(1).options[2]?.disabled).toBe(false);
        expect(screen.getByText("Cluster: one folder, kept by the cluster")).toBeTruthy();
      });

      it("is open with a non-Linux node checked", async () => {
        await editing([LEADER_ID, WORKER_ID, ELIGIBLE_ID]);
        await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
        expect(where(1).options[2]?.disabled).toBe(false);
        expect(screen.getByText("Cluster: one folder, kept by the cluster")).toBeTruthy();
      });

      it("is greyed, saying why, for more than one copy", async () => {
        await editing([LEADER_ID, WORKER_ID], {}, 2);
        await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
        expect(where(1).options[2]?.disabled).toBe(true);
        expect(screen.getByText(ONE_COPY)).toBeTruthy();
        await fireEvent.input(copiesBox(), { target: { value: "1" } });
        expect(where(1).options[2]?.disabled).toBe(false);
        expect(screen.queryByText(ONE_COPY)).toBeNull();
      });

      it("chosen, then with more than one copy, says Cluster needs one copy, once, and can't be saved", async () => {
        const fileFromFields = await editing([LEADER_ID, WORKER_ID], { cluster: ["/config"] });
        expect(where(1).value).toBe("cluster");
        expect(screen.queryByText(ONE_COPY)).toBeNull();
        await fireEvent.input(copiesBox(), { target: { value: "2" } });
        expect(where(1).value).toBe("cluster");
        expect(screen.getByText(ONE_COPY).classList.contains("cannot")).toBe(true);
        // The server's answer gives the same problem: the page says it under
        // the folders alone, and Save waits for a fix.
        await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalledTimes(1));
        await vi.waitFor(() => expect(saveButton().disabled).toBe(true));
        expect(screen.getAllByText(ONE_COPY)).toHaveLength(1);
      });

      it("leaves a non-Linux node greyed, saying it needs Linux", async () => {
        await editing([LEADER_ID, WORKER_ID], { cluster: ["/config"] });
        expect(nodeBox("pi-garage").disabled).toBe(true);
        expect(nodeBox("pi-garage").labels?.[0]?.textContent?.replace(/\s+/g, " ").trim()).toBe(
          "pi-garage darwin/arm64 needs Linux",
        );
      });
    });

    it("shows a network folder no network folder has as unknown", async () => {
      const fields = create(WorkloadFieldsSchema, {
        image: IMAGE,
        copies: 1,
        failover: Failover.MOVE,
        network: [{ networkFolderId: MEDIA_ID, path: "/media" }],
      });
      renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING], { fields })));
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      const where = screen.getByLabelText("Folder 1 kept on") as HTMLSelectElement;
      expect(where.selectedOptions[0]?.text).toBe("Network");
      expect(where.options[1]?.disabled).toBe(false);
      const networkFolder = screen.getByLabelText("Folder 1 network folder") as HTMLSelectElement;
      expect(networkFolder.selectedOptions[0]?.text).toBe("Unknown network folder");
    });

    it("shows an existing container's folders", async () => {
      const fields = create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, local: ["/data"] });
      renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING], { fields })));
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      expect(folderBox(1).value).toBe("/data");
    });

    describe("an image entered", () => {
      const MEDIASERVER = "docker.io/example/mediaserver:latest";
      const LINUXSERVER = "lscr.io/linuxserver/mediaserver:latest";

      async function enter(image: string): Promise<void> {
        await fireEvent.input(imageBox(), { target: { value: image } });
        await fireEvent.change(imageBox());
      }

      it("adds the folders it names as Local, in place of the ones the image before added", async () => {
        const imageFolders = vi.fn((req: WorkloadsServiceImageFoldersRequest) => ({
          paths: req.image === MEDIASERVER ? ["/cache", "/config"] : ["/config", "/data"],
        }));
        const fileFromFields = vi.fn((_req: WorkloadsServiceFileFromFieldsRequest) => ({ file: "made" }));
        renderEditor("#/containers/new", viewOf(), { imageFolders, fileFromFields });
        await screen.findByLabelText("Image");
        await enter(MEDIASERVER);
        await vi.waitFor(() => expect(folderBox(2).value).toBe("/config"));
        expect(folderBox(1).value).toBe("/cache");
        await fireEvent.input(folderBox(2), { target: { value: "/settings" } });
        await enter(LINUXSERVER);
        await vi.waitFor(() => expect(imageFolders).toHaveBeenCalledTimes(2));
        await settled();
        const rows = [1, 2, 3].map((n) => folderBox(n).value);
        expect(rows).toEqual(["/settings", "/config", "/data"]);
        expect(screen.queryByLabelText("Folder 4 in the container")).toBeNull();
        expect(imageFolders.mock.calls.map(([req]) => req.image)).toEqual([MEDIASERVER, LINUXSERVER]);
        await fireEvent.click(tab("File"));
        await vi.waitFor(() => expect(fileFromFields).toHaveBeenCalled());
        expect(fileFromFields.mock.lastCall?.[0].fields).toMatchObject({ local: rows });
      });

      it("says why its folders can't be read, unless the form's problems say it", async () => {
        const imageFolders = vi.fn((req: WorkloadsServiceImageFoldersRequest) => {
          if (req.image === "mediaserver") throw new ConnectError("image must name its registry host", Code.InvalidArgument);
          throw new ConnectError(`reading the folders of ${req.image}: 404 Not Found`, Code.FailedPrecondition);
        });
        renderEditor("#/containers/new", viewOf(), { imageFolders });
        await screen.findByLabelText("Image");
        await enter(MEDIASERVER);
        expect(
          await screen.findByText(`Can't read the image. (reading the folders of ${MEDIASERVER}: 404 Not Found)`),
        ).toBeTruthy();
        await enter("mediaserver");
        await vi.waitFor(() => expect(imageFolders).toHaveBeenCalledTimes(2));
        await settled();
        expect(screen.queryByText(/Can't read the image/)).toBeNull();
      });

      it("adds nothing to a stored container", async () => {
        const imageFolders = vi.fn((_req: WorkloadsServiceImageFoldersRequest) => ({ paths: ["/config"] }));
        renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING])), { imageFolders });
        await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
        await enter(MEDIASERVER);
        await settled();
        expect(imageFolders).not.toHaveBeenCalled();
        expect(screen.queryByLabelText("Folder 1 in the container")).toBeNull();
      });
    });

    it("lists the server's refusal of a folder", async () => {
      renderEditor("#/containers/whoami", viewOf(container("whoami", IMAGE, [RUNNING])), {
        fileFromFields: () => ({ problems: [{ line: 0, message: "LocalFolder=data is not an absolute path" }] }),
      });
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      await fireEvent.click(screen.getByRole("button", { name: "Add a folder" }));
      await fireEvent.input(folderBox(1), { target: { value: "data" } });
      await fireEvent.click(tab("File"));
      await fireEvent.click(tab("Form"));
      expect(await screen.findByText("LocalFolder=data is not an absolute path")).toBeTruthy();
    });
  });

  describe("a file with lines Homestead refuses", () => {
    const IMAGE = "docker.io/example/mediaserver:latest";
    const RAW = `[Container]\nImage=${IMAGE}\nVolume=mediaserver-config:/config\nAddDevice=/dev/dri/renderD128\n`;
    const LEFT = `[Container]\nImage=${IMAGE}\n\n[Homestead]\nLocalFolder=/config\n`;
    const MOVED = "Volume=mediaserver-config:/config: moved to Folders";
    const PICK = "AddDevice=/dev/dri/renderD128: pick it under Devices";
    const answer = (): FieldsAnswer => ({
      fields: { image: IMAGE, copies: 1, failover: Failover.MOVE, local: ["/config"] },
      leftOut: [
        { line: 3, message: MOVED },
        { line: 4, message: PICK },
      ],
      file: LEFT,
    });

    it("keeps the File tab's text while it shows, listing the lines as its problems", async () => {
      renderEditor("#/containers/new", viewOf(), { fieldsFromFile: answer });
      await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
      await typeFile(RAW);
      expect(await screen.findByText(`line 3: ${MOVED}`)).toBeTruthy();
      expect(screen.getByText(`line 4: ${PICK}`)).toBeTruthy();
      expect(fileBox().value).toBe(RAW);
      expect(saveButton().disabled).toBe(true);
    });

    it("opens the form on the file left, listing what was left out, and the File tab shows that file", async () => {
      renderEditor("#/containers/new", viewOf(), { fieldsFromFile: answer });
      await fireEvent.click(await screen.findByRole("tab", { name: "File" }));
      await typeFile(RAW);
      await fireEvent.click(tab("Form"));
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      expect(screen.queryByText("Fix the file first:")).toBeNull();
      expect((screen.getByLabelText("Folder 1 in the container") as HTMLInputElement).value).toBe("/config");
      const list = screen.getByRole("list", { name: "Left out" });
      expect(within(list).getAllByRole("listitem").map((item) => item.textContent)).toEqual([MOVED, PICK]);
      expect(saveButton().disabled).toBe(false);
      await fireEvent.click(tab("File"));
      expect(fileBox().value).toBe(LEFT);
      expect(screen.queryByText(`line 3: ${MOVED}`)).toBeNull();
    });

    it("saves the file left from the form", async () => {
      const createCall = vi.fn((_req: WorkloadsServiceCreateRequest) => ({ version: "v1" }));
      renderEditor("#/containers/new", viewOf(), { fieldsFromFile: answer, create: createCall });
      await fireEvent.input(await screen.findByLabelText("Name"), { target: { value: "mediaserver" } });
      await fireEvent.click(tab("File"));
      await typeFile(RAW);
      await fireEvent.click(tab("Form"));
      await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(createCall).toHaveBeenCalledTimes(1));
      expect(createCall.mock.calls[0]?.[0].source?.source).toEqual({ case: "file", value: LEFT });
    });
  });

  it("notes the ignored lines of the container it opens", async () => {
    renderEditor(
      "#/containers/whoami",
      viewOf(
        container("whoami", "traefik/whoami", [RUNNING], {
          ignored: [{ line: 3, message: "[Install] is ignored" }],
        }),
      ),
    );
    expect(await screen.findByText("Homestead ignores these lines:")).toBeTruthy();
    expect(screen.getByText("line 3: [Install] is ignored")).toBeTruthy();
  });

  it("lists the settings only in the file, to edit on the File tab", async () => {
    renderEditor("#/containers/new", viewOf(), {
      fieldsFromFile: () => ({
        ...fieldsWith("busybox"),
        fileOnly: [create(WorkloadSettingSchema, { line: 9, section: "Container", key: "Network", value: "host" })],
      }),
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Hello world" }));
    const list = await screen.findByRole("list", { name: "Settings only in the file" });
    expect(within(list).getByText("[Container] Network=host")).toBeTruthy();
    expect(screen.getByText("Edit them on the File tab.")).toBeTruthy();
  });

  it("does not let a container be renamed, or started again", async () => {
    renderEditor("#/containers/whoami", viewOf(container("whoami", "traefik/whoami", [RUNNING])));
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    expect(screen.queryByLabelText("Name")).toBeNull();
    expect(screen.queryByRole("button", { name: "Hello world" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Blank" })).toBeNull();
  });
});
