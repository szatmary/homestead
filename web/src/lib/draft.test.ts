import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  WorkloadFieldsSchema,
  WorkloadProblemSchema,
  type WorkloadsServiceFieldsFromFileRequest,
  type WorkloadsServiceFieldsFromFileResponseSchema,
  type WorkloadsServiceFileFromFieldsRequest,
  type WorkloadsServiceFileFromFieldsResponseSchema,
} from "../gen/homestead/v1/public_pb";
import { Failover } from "../gen/homestead/v1/records_pb";
import { held, type Held } from "../testing/dialog";
import { fixtureTransport } from "../testing/fixtures";
import { createClients } from "./api";
import {
  blankForm,
  CONVERT_DELAY_MS,
  fieldsOf,
  fileSecretOf,
  formOf,
  LOCAL,
  NEW_VALUE,
  CLUSTER,
  WorkloadDraft,
  type FormFields,
  type FormSecretFile,
} from "./draft.svelte";

type FieldsAnswer = MessageInitShape<typeof WorkloadsServiceFieldsFromFileResponseSchema>;
type FileAnswer = MessageInitShape<typeof WorkloadsServiceFileFromFieldsResponseSchema>;

// A draft whose conversions the test answers by hand, in the order it
// chooses.
interface Harness {
  draft: WorkloadDraft;
  fileCalls: { req: WorkloadsServiceFieldsFromFileRequest; answer: Held<FieldsAnswer> }[];
  formCalls: { req: WorkloadsServiceFileFromFieldsRequest; answer: Held<FileAnswer> }[];
}

let open: WorkloadDraft | null = null;

// The draft of the container called name: a new one, unnamed, by default.
function harness(name = ""): Harness {
  const fileCalls: Harness["fileCalls"] = [];
  const formCalls: Harness["formCalls"] = [];
  const transport = fixtureTransport(undefined, {
    workloads: {
      fieldsFromFile: (req) => {
        const answer = held<FieldsAnswer>();
        fileCalls.push({ req, answer });
        return answer.promise;
      },
      fileFromFields: (req) => {
        const answer = held<FileAnswer>();
        formCalls.push({ req, answer });
        return answer.promise;
      },
    },
  });
  const draft = new WorkloadDraft(createClients(transport).workloads, name);
  open = draft;
  return { draft, fileCalls, formCalls };
}

function fieldsWith(image: string): FieldsAnswer {
  return { fields: { image, allNodes: true, failover: Failover.MOVE } };
}

// Call i, which the test knows was made: with fake timers, the advance that
// made it has run every answer since.
function nth<T>(calls: T[], i: number): T {
  const call = calls[i];
  if (call === undefined) throw new Error(`no call ${i} yet; ${calls.length} so far`);
  return call;
}

// Call i, once the transport has handed it to the fixture.
async function asked<T>(calls: T[], i: number): Promise<T> {
  await vi.waitFor(() => nth(calls, i));
  return nth(calls, i);
}

// Waits for every answer already given to reach the draft: the fixture
// transport answers in promises alone, so one task is enough.
async function settled(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0));
}

afterEach(() => {
  open?.close();
  open = null;
  vi.useRealTimers();
});

describe("WorkloadDraft", () => {
  it("reads the file's fields half a second after the last keystroke, not before", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("[Container]\nImage=nginx\n");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS - 1);
    h.draft.editFile("[Container]\nImage=nginx:1\n");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS - 1);
    expect(h.fileCalls).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.fileCalls.map((c) => c.req.file)).toEqual(["[Container]\nImage=nginx:1\n"]);
    nth(h.fileCalls, 0).answer.resolve(fieldsWith("nginx:1"));
    await vi.waitFor(() => expect(h.draft.form.image).toBe("nginx:1"));
    expect(h.draft.edited).toBeNull();
  });

  it("drops an answer that arrives after a newer keystroke, whichever answer comes first", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("one");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    h.draft.editFile("two");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    expect(h.fileCalls.map((c) => c.req.file)).toEqual(["one", "two"]);

    nth(h.fileCalls, 1).answer.resolve(fieldsWith("image-two"));
    await vi.waitFor(() => expect(h.draft.form.image).toBe("image-two"));
    nth(h.fileCalls, 0).answer.resolve({ problems: [{ line: 1, message: "about one" }] });
    await vi.advanceTimersByTimeAsync(0);
    expect(h.draft.form.image).toBe("image-two");
    expect(h.draft.fileProblems).toEqual([]);

    h.draft.editFile("three");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    h.draft.editFile("four");
    nth(h.fileCalls, 2).answer.resolve(fieldsWith("image-three"));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.draft.form.image).toBe("image-two");
    expect(h.draft.edited).toBe("file");
  });

  it("drops an answer for the form once the user has typed in it again", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.draft.form.image = "nginx";
    h.draft.formEdited();
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    h.draft.form.image = "nginx:1";
    h.draft.formEdited();
    nth(h.formCalls, 0).answer.resolve({ file: "[Container]\nImage=nginx\n" });
    await vi.advanceTimersByTimeAsync(0);
    expect(h.draft.file).toBe("");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    expect(nth(h.formCalls, 1).req.fields?.image).toBe("nginx:1");
    nth(h.formCalls, 1).answer.resolve({ file: "[Container]\nImage=nginx:1\n" });
    await vi.waitFor(() => expect(h.draft.file).toBe("[Container]\nImage=nginx:1\n"));
  });

  it("converts at once on a switch to the tab that is out of date, and asks only once", async () => {
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("[Container]\nImage=nginx\n");
    h.draft.show("form");
    expect(h.draft.outOfDate).toBe(true);
    h.draft.show("file");
    h.draft.show("form");
    const first = await asked(h.fileCalls, 0);
    await settled();
    expect(h.fileCalls).toHaveLength(1);
    first.answer.resolve(fieldsWith("nginx"));
    await vi.waitFor(() => expect(h.draft.outOfDate).toBe(false));
    expect(h.draft.form.image).toBe("nginx");
  });

  it("edits the file it holds, so its other settings stay", async () => {
    const h = harness();
    const file = "[Homestead]\nCopies=all\n[Container]\nImage=nginx\nNetwork=host\n";
    h.draft.load(file, create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE }), [], []);
    h.draft.form.image = "nginx:1";
    h.draft.formEdited();
    h.draft.show("file");
    expect((await asked(h.formCalls, 0)).req.currentFile).toBe(file);
  });

  it("keeps the file and says why while the fields have problems", async () => {
    const h = harness();
    h.draft.load("the file", create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE }), [], []);
    h.draft.form.image = "";
    h.draft.formEdited();
    h.draft.show("file");
    (await asked(h.formCalls, 0)).answer.resolve({ problems: [{ line: 0, message: "a container needs an image" }] });
    await vi.waitFor(() => expect(h.draft.formProblems.map((p) => p.message)).toEqual(["a container needs an image"]));
    expect(h.draft.file).toBe("the file");
    expect(h.draft.outOfDate).toBe(false);
  });

  it("names a port that is not a number itself, and asks the server nothing", async () => {
    const h = harness();
    h.draft.form.image = "nginx";
    h.draft.form.ports.push({ host: "80a", container: "80", protocol: "tcp" });
    h.draft.formEdited();
    h.draft.show("file");
    await vi.waitFor(() => expect(h.draft.formProblems).toHaveLength(1));
    expect(h.formCalls).toHaveLength(0);
    expect(h.draft.formProblems[0]?.message).toBe('port 1: the port on the node, "80a", is not a number');
  });

  it("shows a failed conversion's error, and tries again when asked", async () => {
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("x");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.reject(new ConnectError("no leader", Code.Unavailable));
    await vi.waitFor(() => expect(h.draft.error).toMatch(/no leader/));
    expect(h.draft.outOfDate).toBe(true);
    h.draft.retry();
    expect(h.draft.error).toBeNull();
    (await asked(h.fileCalls, 1)).answer.resolve(fieldsWith("x"));
    await vi.waitFor(() => expect(h.draft.outOfDate).toBe(false));
  });

  it("loads a whole file at once, and reads its fields at once", async () => {
    const h = harness();
    h.draft.loadFile("hello");
    expect(h.draft.file).toBe("hello");
    expect((await asked(h.fileCalls, 0)).req.file).toBe("hello");
  });

  it("saves the form's latest fields as the file they make, once that answer comes", async () => {
    const h = harness();
    h.draft.form.image = "nginx";
    h.draft.formEdited();
    const saved = h.draft.fileToSave();
    (await asked(h.formCalls, 0)).answer.resolve({ file: "[Container]\nImage=nginx\n" });
    expect(await saved).toBe("[Container]\nImage=nginx\n");
  });

  it("saves nothing from the form while its fields have problems", async () => {
    const h = harness();
    h.draft.formEdited();
    const saved = h.draft.fileToSave();
    (await asked(h.formCalls, 0)).answer.resolve({ problems: [{ line: 0, message: "a container needs an image" }] });
    expect(await saved).toBeNull();
  });

  it("saves from the tab showing when Save was pressed, whichever shows once the form's file answers", async () => {
    const h = harness();
    h.draft.load("the old file", create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE }), [], []);
    h.draft.form.image = "";
    h.draft.formEdited();
    const saved = h.draft.fileToSave();
    h.draft.show("file");
    (await asked(h.formCalls, 0)).answer.resolve({ problems: [{ line: 0, message: "a container needs an image" }] });
    expect(await saved).toBeNull();
  });

  it("forgets the form's problems once the file is read again, problems or not", async () => {
    const h = harness();
    h.draft.load("the file", create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE }), [], []);
    h.draft.form.image = "";
    h.draft.formEdited();
    h.draft.show("file");
    (await asked(h.formCalls, 0)).answer.resolve({ problems: [{ line: 0, message: "a container needs an image" }] });
    await vi.waitFor(() => expect(h.draft.formProblems).toHaveLength(1));
    h.draft.editFile("broken");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve({ problems: [{ line: 1, message: "not a section" }] });
    await vi.waitFor(() => expect(h.draft.fileProblems).toHaveLength(1));
    expect(h.draft.formProblems).toEqual([]);
  });

  it("shows the ignored lines of a loaded container, and of the file its form makes", async () => {
    const h = harness();
    const stored = create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE });
    h.draft.load("the file", stored, [], [create(WorkloadProblemSchema, { line: 3, message: "[Install] is ignored" })]);
    expect(h.draft.ignored.map((p) => p.message)).toEqual(["[Install] is ignored"]);
    h.draft.form.image = "nginx:2";
    h.draft.formEdited();
    h.draft.show("file");
    (await asked(h.formCalls, 0)).answer.resolve({
      file: "the new file",
      ignored: [{ line: 4, message: "[Install] is ignored" }],
    });
    await vi.waitFor(() => expect(h.draft.file).toBe("the new file"));
    expect(h.draft.ignored.map((p) => p.line)).toEqual([4]);
  });

  it("keeps the lines the file's answer says are ignored, which are no problems", async () => {
    const h = harness();
    h.draft.editFile("[Unit]\nAfter=x\n");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve({
      fields: { image: "nginx", allNodes: true, failover: Failover.MOVE },
      ignored: [{ line: 2, message: "After= is ignored" }],
    });
    await vi.waitFor(() => expect(h.draft.ignored).toHaveLength(1));
    expect(h.draft.ignored.map((p) => p.message)).toEqual(["After= is ignored"]);
    expect(h.draft.problems).toEqual([]);
    h.draft.blank();
    expect(h.draft.ignored).toEqual([]);
  });

  describe("a file with lines Homestead refuses", () => {
    const RAW = "[Container]\nImage=nginx\nVolume=data:/data\nAddDevice=/dev/dri/renderD128\n\n[Install]\nWantedBy=default.target\n";
    const LEFT = "[Container]\nImage=nginx\n\n[Install]\nWantedBy=default.target\n\n[Homestead]\nLocalFolder=/data\n";
    const MOVED = "Volume=data:/data: moved to Folders";
    const PICK = "AddDevice=/dev/dri/renderD128: pick it under Devices";
    const LEFT_OUT = [MOVED, PICK];
    const answer: FieldsAnswer = {
      fields: { image: "nginx", copies: 1, failover: Failover.MOVE, local: ["/data"] },
      ignored: [{ line: 4, message: "[Install] is ignored" }],
      leftOut: [
        { line: 3, message: MOVED },
        { line: 4, message: PICK },
      ],
      file: LEFT,
    };

    it("keeps the File tab's text while it shows, and takes the file left when the Form tab shows", async () => {
      vi.useFakeTimers();
      const h = harness();
      h.draft.show("file");
      h.draft.editFile(RAW);
      await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
      nth(h.fileCalls, 0).answer.resolve(answer);
      await vi.advanceTimersByTimeAsync(0);
      expect(h.draft.form.folders).toEqual([{ path: "/data", keptOn: LOCAL, readOnly: false }]);
      expect(h.draft.file).toBe(RAW);
      // The text holds the lines, so saving it would be refused; the ignored
      // lines are the file left's, which the File tab does not hold yet.
      expect(h.draft.problems.map((p) => [p.line, p.message])).toEqual([
        [3, MOVED],
        [4, PICK],
      ]);
      expect(h.draft.ignored).toEqual([]);

      h.draft.show("form");
      expect(h.draft.file).toBe(LEFT);
      expect(h.draft.leftOut.map((p) => p.message)).toEqual(LEFT_OUT);
      expect(h.draft.ignored.map((p) => p.line)).toEqual([4]);
      expect(h.draft.problems).toEqual([]);
      expect(await h.draft.fileToSave()).toBe(LEFT);
      h.draft.show("file");
      expect(h.draft.file).toBe(LEFT);
      expect(h.draft.problems).toEqual([]);
    });

    it("keeps the File tab's problems while the user types, until the next answer replaces them", async () => {
      vi.useFakeTimers();
      const h = harness();
      h.draft.show("file");
      h.draft.editFile(RAW);
      await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
      nth(h.fileCalls, 0).answer.resolve(answer);
      await vi.advanceTimersByTimeAsync(0);

      const typed = RAW.replace("AddDevice=/dev/dri/renderD128\n", "");
      h.draft.editFile(typed);
      expect(h.draft.problems.map((p) => p.message)).toEqual(LEFT_OUT);
      expect(await h.draft.fileToSave()).toBeNull();
      await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
      nth(h.fileCalls, 1).answer.resolve({ ...answer, leftOut: [{ line: 3, message: MOVED }] });
      await vi.advanceTimersByTimeAsync(0);
      expect(h.draft.problems.map((p) => p.message)).toEqual([MOVED]);
      expect(h.draft.file).toBe(typed);

      h.draft.editFile("[Container]\nImage=nginx\n");
      await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
      nth(h.fileCalls, 2).answer.resolve(fieldsWith("nginx"));
      await vi.advanceTimersByTimeAsync(0);
      expect(h.draft.problems).toEqual([]);
    });

    it("takes the file left at once while the Form tab shows", async () => {
      const h = harness();
      h.draft.loadFile(RAW);
      (await asked(h.fileCalls, 0)).answer.resolve(answer);
      await vi.waitFor(() => expect(h.draft.file).toBe(LEFT));
      expect(h.draft.leftOut.map((p) => p.message)).toEqual(LEFT_OUT);
      expect(await h.draft.fileToSave()).toBe(LEFT);
    });

    it("forgets the lines left out once the file is edited again, and keeps the text an answer without any gives", async () => {
      const h = harness();
      h.draft.loadFile(RAW);
      (await asked(h.fileCalls, 0)).answer.resolve(answer);
      await vi.waitFor(() => expect(h.draft.leftOut).toHaveLength(2));
      h.draft.form.image = "nginx:1";
      h.draft.formEdited();
      expect(h.draft.leftOut).toHaveLength(2);
      (await asked(h.formCalls, 0)).answer.resolve({ file: LEFT.replace("nginx", "nginx:1") });
      await vi.waitFor(() => expect(h.draft.edited).toBeNull());
      h.draft.show("file");
      h.draft.editFile("[Container]\nImage=nginx:2\n");
      expect(h.draft.leftOut).toEqual([]);
      h.draft.show("form");
      (await asked(h.fileCalls, 1)).answer.resolve(fieldsWith("nginx:2"));
      await vi.waitFor(() => expect(h.draft.form.image).toBe("nginx:2"));
      expect(h.draft.file).toBe("[Container]\nImage=nginx:2\n");
      expect(h.draft.leftOut).toEqual([]);
    });
  });

  it("saves the File tab's text as it is", async () => {
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("typed");
    expect(await h.draft.fileToSave()).toBe("typed");
  });

  it("is dirty from an edit of either tab or a loaded file until a load or a save", () => {
    const h = harness();
    const stored = create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE });
    expect(h.draft.dirty).toBe(false);
    h.draft.formEdited();
    expect(h.draft.dirty).toBe(true);
    h.draft.load("the file", stored, [], []);
    expect(h.draft.dirty).toBe(false);
    h.draft.show("file");
    h.draft.editFile("typed");
    expect(h.draft.dirty).toBe(true);
    h.draft.saved();
    expect(h.draft.dirty).toBe(false);
    h.draft.loadFile("a template");
    expect(h.draft.dirty).toBe(true);
    h.draft.blank();
    expect(h.draft.dirty).toBe(false);
  });

  it("once closed, drops the answer in flight", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("one");
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    h.draft.close();
    nth(h.fileCalls, 0).answer.resolve(fieldsWith("one"));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.draft.form.image).toBe("");
  });

  it("once closed, asks nothing more", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.draft.show("file");
    h.draft.editFile("one");
    h.draft.close();
    await vi.advanceTimersByTimeAsync(CONVERT_DELAY_MS);
    h.draft.retry();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.fileCalls).toHaveLength(0);
  });
});

describe("a draft's secrets", () => {
  const TYPED = "claim-8d2f";
  const encoded = (value: string) => new TextEncoder().encode(value);

  // The fields of mediaserver, its variable CLAIM_TOKEN taken from secret.
  function fieldsNaming(secret: string): FieldsAnswer {
    return {
      fields: {
        image: "mediaserver/mediaserver",
        allNodes: true,
        failover: Failover.MOVE,
        environment: [{ key: "CLAIM_TOKEN", secret }],
      },
    };
  }

  // Ticks Secret on a new variable, CLAIM_TOKEN, and types its value.
  function typed(h: Harness): void {
    h.draft.form.environment.push({ key: "CLAIM_TOKEN", value: TYPED, secret: true, secretName: NEW_VALUE });
    h.draft.formEdited();
  }

  // Shows the File tab, as the file written for the form.
  async function fileWritten(h: Harness, i: number): Promise<void> {
    h.draft.show("file");
    (await asked(h.formCalls, i)).answer.resolve({ file: `the file ${i}` });
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
  }

  it("gives the values typed by the secret's name, as UTF-8, and none for a secret left alone", () => {
    const h = harness("mediaserver");
    h.draft.form.environment.push(
      { key: "CLAIM_TOKEN", value: "claim-ü", secret: true, secretName: NEW_VALUE },
      { key: "DB_PASSWORD", value: "", secret: true, secretName: "immich-server/DB_PASSWORD" },
      { key: "TZ", value: "Europe/London", secret: false, secretName: NEW_VALUE },
    );
    expect(h.draft.secretValues()).toEqual({ "mediaserver/CLAIM_TOKEN": encoded("claim-ü") });
  });

  it("refuses two different values typed for one secret", () => {
    const h = harness("mediaserver");
    h.draft.form.environment.push(
      { key: "DB_PASSWORD", value: "one", secret: true, secretName: "immich-server/DB_PASSWORD" },
      { key: "DB_PASS", value: "two", secret: true, secretName: "immich-server/DB_PASSWORD" },
    );
    expect(() => h.draft.secretValues()).toThrow("immich-server/DB_PASSWORD is given two different values");
  });

  it("keeps a value typed when a read of the file replaces the form, while the file names its secret", async () => {
    const h = harness("mediaserver");
    typed(h);
    await fileWritten(h, 0);
    h.draft.editFile("the file, edited");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsNaming("mediaserver/CLAIM_TOKEN"));
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    expect(h.draft.form.environment).toEqual([
      { key: "CLAIM_TOKEN", value: TYPED, secret: true, secretName: "mediaserver/CLAIM_TOKEN" },
    ]);

    h.draft.show("file");
    h.draft.editFile("the file, naming another secret");
    h.draft.show("form");
    (await asked(h.fileCalls, 1)).answer.resolve(fieldsNaming("mediaserver/SERVER_TOKEN"));
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    expect(h.draft.form.environment[0]?.value).toBe("");
    expect(h.draft.secretValues()).toEqual({});
  });

  it("reads the File tab's text before a save while a value is typed, so that a value goes only with a file that names its secret", async () => {
    const h = harness("mediaserver");
    typed(h);
    await fileWritten(h, 0);
    h.draft.editFile("[Container]\nImage=mediaserver/mediaserver\n");
    const saved = h.draft.fileToSave();
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsWith("mediaserver/mediaserver"));
    expect(await saved).toBe("[Container]\nImage=mediaserver/mediaserver\n");
    expect(h.draft.secretValues()).toEqual({});
  });

  it("names a new value's secret after the container's name, and writes the file again when it changes", async () => {
    const h = harness("videos");
    typed(h);
    h.draft.show("file");
    expect((await asked(h.formCalls, 0)).req.fields?.environment).toMatchObject([
      { key: "CLAIM_TOKEN", value: "", secret: "videos/CLAIM_TOKEN" },
    ]);
    nth(h.formCalls, 0).answer.resolve({ file: "the file for videos" });
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    h.draft.rename("mediaserver");
    expect(h.draft.name).toBe("mediaserver");
    h.draft.show("file");
    expect((await asked(h.formCalls, 1)).req.fields?.environment).toMatchObject([
      { key: "CLAIM_TOKEN", value: "", secret: "mediaserver/CLAIM_TOKEN" },
    ]);
    expect(h.draft.secretValues()).toEqual({ "mediaserver/CLAIM_TOKEN": encoded(TYPED) });
  });

  it("writes nothing on a rename while no new value waits for the name, or while the file has problems", async () => {
    const h = harness("");
    h.draft.rename("web");
    expect(h.draft.edited).toBeNull();
    expect(h.draft.dirty).toBe(false);

    typed(h);
    await fileWritten(h, 0);
    h.draft.editFile("broken");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve({ problems: [{ line: 1, message: "not a section" }] });
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    h.draft.rename("mediaserver");
    expect(h.draft.edited).toBeNull();
    expect(h.draft.file).toBe("broken");
  });

  it("carries no value typed over to a file loaded in place of the definition", async () => {
    const h = harness("mediaserver");
    typed(h);
    h.draft.loadFile("the mediaserver file, dropped");
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsNaming("mediaserver/CLAIM_TOKEN"));
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    expect(h.draft.form.environment[0]?.value).toBe("");
    expect(h.draft.secretValues()).toEqual({});
  });

  it("once saved, forgets the values typed, and names each new value's secret as it was saved", () => {
    const h = harness("mediaserver");
    typed(h);
    h.draft.saved();
    expect(h.draft.form.environment).toEqual([
      { key: "CLAIM_TOKEN", value: "", secret: true, secretName: "mediaserver/CLAIM_TOKEN" },
    ]);
    expect(h.draft.secretValues()).toEqual({});
  });
});

describe("the form's fields", () => {
  const NETWORK_FOLDER_ID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a";

  it("go to the wire and back unchanged", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "nginx",
      command: 'sh -c "exec nginx"',
      ports: [{ host: 8080, container: 80, protocol: "tcp" }],
      environment: [{ key: "A", value: "b c" }],
      copies: 2,
      nodes: ["aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"],
      failover: Failover.STAY,
    });
    expect(fieldsOf(formOf(fields), "web")).toEqual(fields);
  });

  it("send every node as all nodes with no number of copies, and no failover, which has no meaning there", () => {
    const form = blankForm();
    form.copies = 3;
    form.failover = Failover.STAY;
    form.allNodes = true;
    expect(fieldsOf(form, "web")).toMatchObject({ allNodes: true, copies: 0, failover: Failover.UNSPECIFIED });
    form.allNodes = false;
    expect(fieldsOf(form, "web")).toMatchObject({ allNodes: false, copies: 3, failover: Failover.STAY });
  });

  it("of a container on every node start a number of copies at 1 that moves, should the user choose one", () => {
    // The server reads a file with no Failover= as MOVE, on every node too.
    const fields = create(WorkloadFieldsSchema, { image: "nginx", allNodes: true, failover: Failover.MOVE });
    const form = formOf(fields);
    expect(form).toMatchObject({ allNodes: true, copies: 1, failover: Failover.MOVE });
    expect(fieldsOf(form, "web")).toEqual(create(WorkloadFieldsSchema, { image: "nginx", allNodes: true }));
    form.allNodes = false;
    expect(fieldsOf(form, "web")).toMatchObject({ allNodes: false, copies: 1, failover: Failover.MOVE });
  });

  it("send a failover the server takes, STAY or MOVE, with every number of copies", () => {
    for (const failover of [Failover.STAY, Failover.MOVE]) {
      const form = blankForm();
      form.image = "nginx";
      form.failover = failover;
      expect(fieldsOf(form, "web")).toMatchObject({ allNodes: false, copies: 1, failover });
    }
    expect(blankForm().failover).toBe(Failover.MOVE);
  });

  it("send a number of copies the server can judge, and name one the wire cannot carry", () => {
    const form = blankForm();
    form.image = "nginx";
    const problems = (copies: number | null) => {
      form.copies = copies;
      const result = fieldsOf(form, "web");
      return Array.isArray(result) ? result.map((p) => [p.line, p.message]) : [];
    };
    expect(problems(null)).toEqual([[0, "the number of copies is empty"]]);
    expect(problems(2.5)).toEqual([[0, "2.5 is not a number of copies: use a whole number from 1"]]);
    expect(problems(-1)).toEqual([[0, "-1 is not a number of copies: use a whole number from 1"]]);
    expect(problems(2 ** 32)).toEqual([[0, "4294967296 is not a number of copies: use a whole number from 1"]]);
    form.copies = 0;
    expect(fieldsOf(form, "web")).toMatchObject({ copies: 0 });
  });

  it("start blank, with one copy on any node", () => {
    expect(blankForm()).toEqual({
      image: "",
      command: "",
      ports: [],
      environment: [],
      copies: 1,
      allNodes: false,
      nodes: [],
      failover: Failover.MOVE,
      folders: [],
      devices: [],
      keepLogs: false,
      group: "",
      secretFiles: [],
    });
  });

  it("round-trip the shared devices it uses", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "nginx",
      copies: 1,
      failover: Failover.MOVE,
      devices: ["gpu", "zigbee"],
    });
    const form = formOf(fields);
    expect(form.devices).toEqual(["gpu", "zigbee"]);
    expect(fieldsOf(form, "web")).toEqual(fields);
  });

  it("round-trip its Local, Network and Cluster folders, a Network one read-only or not", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "nginx",
      copies: 1,
      failover: Failover.MOVE,
      local: ["/data", "/data/db"],
      network: [
        { networkFolderId: NETWORK_FOLDER_ID, path: "/media" },
        { networkFolderId: NETWORK_FOLDER_ID, path: "/photos", readOnly: true },
      ],
      cluster: ["/config"],
    });
    const form = formOf(fields);
    expect(form.folders).toEqual([
      { path: "/data", keptOn: LOCAL, readOnly: false },
      { path: "/data/db", keptOn: LOCAL, readOnly: false },
      { path: "/media", keptOn: NETWORK_FOLDER_ID, readOnly: false },
      { path: "/photos", keptOn: NETWORK_FOLDER_ID, readOnly: true },
      { path: "/config", keptOn: CLUSTER, readOnly: false },
    ]);
    expect(fieldsOf(form, "web")).toEqual(fields);
  });

  it("send a port the server can judge, and name one the wire cannot carry", () => {
    const form = blankForm();
    form.ports = [
      { host: "0", container: "70000", protocol: "udp" },
      { host: "", container: "80", protocol: "tcp" },
      { host: "-1", container: "99999999999", protocol: "tcp" },
    ];
    const result = fieldsOf(form, "web");
    if (!Array.isArray(result)) throw new Error("expected problems");
    expect(result.map((p) => [p.line, p.message])).toEqual([
      [0, "port 2 has no port on the node"],
      [0, 'port 3: the port on the node, "-1", is not a number'],
      [0, 'port 3: the port in the container, "99999999999", is not a number'],
    ]);
    form.ports = [{ host: "0", container: "70000", protocol: "udp" }];
    expect(fieldsOf(form, "web")).toMatchObject({ ports: [{ host: 0, container: 70000, protocol: "udp" }] });
  });

  it("round-trip a variable that names a secret, which has no value either way", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "mediaserver/mediaserver",
      copies: 1,
      failover: Failover.MOVE,
      environment: [
        { key: "TZ", value: "Europe/London" },
        { key: "CLAIM_TOKEN", secret: "mediaserver/CLAIM_TOKEN" },
      ],
    });
    const form = formOf(fields);
    expect(form.environment).toEqual([
      { key: "TZ", value: "Europe/London", secret: false, secretName: NEW_VALUE },
      { key: "CLAIM_TOKEN", value: "", secret: true, secretName: "mediaserver/CLAIM_TOKEN" },
    ]);
    expect(fieldsOf(form, "mediaserver")).toEqual(fields);
  });

  it("send the name of a secret and never a value typed for it, naming a new value's secret after the container and the variable", () => {
    const form = blankForm();
    form.image = "mediaserver/mediaserver";
    form.environment = [
      { key: "CLAIM_TOKEN", value: "claim-8d2f", secret: true, secretName: NEW_VALUE },
      { key: "DB_PASSWORD", value: "hunter2", secret: true, secretName: "immich-server/DB_PASSWORD" },
    ];
    expect(fieldsOf(form, "mediaserver")).toMatchObject({
      environment: [
        { key: "CLAIM_TOKEN", value: "", secret: "mediaserver/CLAIM_TOKEN" },
        { key: "DB_PASSWORD", value: "", secret: "immich-server/DB_PASSWORD" },
      ],
    });
  });

  it("name a new value's secret only once the container has a name", () => {
    const form = blankForm();
    form.environment = [{ key: "CLAIM_TOKEN", value: "", secret: true, secretName: NEW_VALUE }];
    const result = fieldsOf(form, "");
    if (!Array.isArray(result)) throw new Error("expected problems");
    expect(result.map((p) => [p.line, p.message])).toEqual([[0, "name the container first: new secrets take its name"]]);
    form.environment = [{ key: "CLAIM_TOKEN", value: "", secret: true, secretName: "immich-server/DB_PASSWORD" }];
    expect(fieldsOf(form, "")).toMatchObject({ environment: [{ secret: "immich-server/DB_PASSWORD" }] });
  });

  it("break the contract with a variable that names a secret and has a value", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "mediaserver/mediaserver",
      allNodes: true,
      failover: Failover.MOVE,
      environment: [{ key: "CLAIM_TOKEN", value: "claim-8d2f", secret: "mediaserver/CLAIM_TOKEN" }],
    });
    expect(() => formOf(fields)).toThrow(
      "The server broke the API's contract: the variable CLAIM_TOKEN names a secret and has a value.",
    );
  });

  it("name the ports' problems and the copies' together", () => {
    const form = blankForm();
    form.ports = [{ host: "", container: "80", protocol: "tcp" }];
    form.copies = null;
    const result = fieldsOf(form, "web");
    if (!Array.isArray(result)) throw new Error("expected problems");
    expect(result.map((p) => p.message)).toEqual(["port 1 has no port on the node", "the number of copies is empty"]);
  });
});

describe("a draft's secret files", () => {
  const KEY = "app1/etc/app/key";
  const BYTES = Uint8Array.of(0x61, 0x0d, 0x0a, 0x00, 0x62);

  function row(more: Partial<FormSecretFile> = {}): FormSecretFile {
    return { path: "/etc/app/key", secretName: NEW_VALUE, mode: "0400", upload: null, ...more };
  }

  function fieldsNaming(secretFiles: { path: string; secret: string; mode: number }[]): FieldsAnswer {
    return { fields: { image: "app1", allNodes: true, failover: Failover.MOVE, secretFiles } };
  }

  it("has none on a blank form", () => {
    expect(blankForm().secretFiles).toEqual([]);
  });

  it("formOf maps secret files", () => {
    const fields = create(WorkloadFieldsSchema, {
      image: "app1",
      copies: 1,
      failover: Failover.MOVE,
      secretFiles: [{ path: "/etc/app/key", secret: KEY, mode: 0o400 }],
    });
    const form = formOf(fields);
    expect(form.secretFiles).toEqual([row({ secretName: KEY })]);
    expect(fieldsOf(form, "app1")).toEqual(fields);
  });

  it("fieldsOf names a new file row after the container and path", () => {
    const form = blankForm();
    form.secretFiles = [row()];
    expect(fileSecretOf(row(), "app1")).toBe(KEY);
    expect(fieldsOf(form, "app1")).toMatchObject({ secretFiles: [{ path: "/etc/app/key", secret: KEY, mode: 0o400 }] });
  });

  it("fieldsOf keeps a saved file row's secret name when its path changes", () => {
    const form = blankForm();
    form.secretFiles = [row({ secretName: KEY, path: "/etc/app/token" })];
    expect(fieldsOf(form, "app1")).toMatchObject({ secretFiles: [{ path: "/etc/app/token", secret: KEY }] });
  });

  it("fieldsOf refuses a mode that is not octal up to 0777", () => {
    for (const mode of ["0800", "rw", "01000", ""]) {
      const form = blankForm();
      form.secretFiles = [row({ mode })];
      const result = fieldsOf(form, "app1");
      if (!Array.isArray(result)) throw new Error(`expected a problem for mode "${mode}"`);
      expect(result.map((p) => p.message)).toEqual([`file 1: the mode, "${mode}", is not octal up to 0777`]);
    }
    const form = blankForm();
    form.secretFiles = [row({ mode: "777" })];
    expect(fieldsOf(form, "app1")).toMatchObject({ secretFiles: [{ mode: 0o777 }] });
  });

  it("names a new file row's secret only once the container has a name", () => {
    const form = blankForm();
    form.secretFiles = [row()];
    const result = fieldsOf(form, "");
    if (!Array.isArray(result)) throw new Error("expected problems");
    expect(result.map((p) => p.message)).toEqual(["name the container first: new secrets take its name"]);
  });

  it("secretValues keeps an upload's bytes exactly", () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(row({ upload: { name: "key.bin", bytes: BYTES } }), row({ path: "/etc/app/cert" }));
    expect(h.draft.secretValues()).toEqual({ [KEY]: BYTES });
  });

  it("refuses a new value that a variable and a file both give one secret, or two files differently", () => {
    const h = harness("app1");
    h.draft.form.environment.push({ key: "TOKEN", value: "one", secret: true, secretName: KEY });
    h.draft.form.secretFiles.push(row({ secretName: KEY, upload: { name: "key.bin", bytes: BYTES } }));
    expect(() => h.draft.secretValues()).toThrow(`${KEY} is given two different values`);
    expect(fieldsOf(h.draft.form, "app1")).toEqual([expect.objectContaining({ message: `${KEY} is given two different values` })]);
    h.draft.form.environment = [];
    h.draft.form.secretFiles.push(row({ secretName: KEY, upload: { name: "key.bin", bytes: Uint8Array.of(1) } }));
    expect(() => h.draft.secretValues()).toThrow(`${KEY} is given two different values`);
  });

  it("refuses a new file row whose secret another row already names", () => {
    const upload = { name: "new.bin", bytes: BYTES };
    const others: Partial<FormFields>[] = [
      { secretFiles: [row({ path: "/etc/app/old", secretName: KEY })] },
      { environment: [{ key: "TOKEN", value: "", secret: true, secretName: KEY }] },
    ];
    for (const other of others) {
      const h = harness("app1");
      Object.assign(h.draft.form, other);
      h.draft.form.secretFiles.push(row({ upload }));
      expect(fieldsOf(h.draft.form, "app1")).toEqual([expect.objectContaining({ message: `${KEY} is in use` })]);
      expect(() => h.draft.secretValues()).toThrow(`${KEY} is in use`);
    }
  });

  it("refuses a new variable row whose secret another row already names", () => {
    const h = harness("app1");
    h.draft.form.environment.push(
      { key: "OLD_TOKEN", value: "", secret: true, secretName: "app1/TOKEN" },
      { key: "TOKEN", value: "new", secret: true, secretName: NEW_VALUE },
    );
    expect(fieldsOf(h.draft.form, "app1")).toEqual([expect.objectContaining({ message: "app1/TOKEN is in use" })]);
    expect(() => h.draft.secretValues()).toThrow("app1/TOKEN is in use");
  });

  it("lets rows that picked a secret network folder it", () => {
    const h = harness("app1");
    h.draft.form.environment.push({ key: "TOKEN", value: "", secret: true, secretName: KEY });
    h.draft.form.secretFiles.push(row({ secretName: KEY }));
    expect(fieldsOf(h.draft.form, "app1")).toMatchObject({ secretFiles: [{ secret: KEY }] });
    expect(h.draft.secretValues()).toEqual({});
  });

  it("gives a saved row no upload of a new row that clashed with it", async () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(
      row({ path: "/etc/app/old", secretName: KEY }),
      row({ upload: { name: "new.bin", bytes: BYTES } }),
    );
    h.draft.show("file");
    h.draft.editFile("the file");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsNaming([{ path: "/etc/app/old", secret: KEY, mode: 0o400 }]));
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    expect(h.draft.secretValues()).toEqual({});
  });

  it("keeps an upload when a read of the file replaces the form, while the file names its secret", async () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(row({ upload: { name: "key.bin", bytes: BYTES } }));
    h.draft.show("file");
    h.draft.editFile("the file");
    h.draft.show("form");
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsNaming([{ path: "/etc/app/key", secret: KEY, mode: 0o400 }]));
    await vi.waitFor(() => expect(h.draft.edited).toBeNull());
    expect(h.draft.secretValues()).toEqual({ [KEY]: BYTES });
    expect(h.draft.form.secretFiles[0]?.upload?.name).toBe("key.bin");
  });

  it("reads the File tab's text before a save while a file is chosen", async () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(row({ upload: { name: "key.bin", bytes: BYTES } }));
    h.draft.show("file");
    h.draft.editFile("[Container]\nImage=app1\n");
    const saved = h.draft.fileToSave();
    (await asked(h.fileCalls, 0)).answer.resolve(fieldsNaming([]));
    expect(await saved).toBe("[Container]\nImage=app1\n");
    expect(h.draft.secretValues()).toEqual({});
  });

  it("writes the file again on a rename while a new file row waits for the name", () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(row());
    h.draft.rename("app2");
    expect(h.draft.edited).toBe("form");
  });

  it("once saved, forgets the uploads and keeps each row's name", () => {
    const h = harness("app1");
    h.draft.form.secretFiles.push(row({ upload: { name: "key.bin", bytes: BYTES } }));
    h.draft.saved();
    expect(h.draft.form.secretFiles).toEqual([row({ secretName: KEY })]);
    expect(h.draft.secretValues()).toEqual({});
  });
});
