// The container editor's definition (spec §6.8): its file, on the File tab,
// and the form's fields, on the Form tab, kept in step as the user edits
// either. The page has no quadlet code of its own: WorkloadsService reads
// the fields out of a file (FieldsFromFile), and writes the file for the
// fields (FileFromFields) by editing the file the editor holds, so that every
// line no field names stays as it was. FieldsFromFile reads a file with lines
// Homestead refuses without them, and gives the file they leave: the Form
// tab is that file's, so the editor takes it once the Form tab shows.

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, type Client } from "@connectrpc/connect";
import {
  WorkloadFieldsSchema,
  WorkloadProblemSchema,
  type WorkloadFields,
  type WorkloadProblem,
  type WorkloadSetting,
  type WorkloadsService,
} from "../gen/homestead/v1/public_pb";
import { Failover } from "../gen/homestead/v1/records_pb";
import { required } from "./api";
import type { Tab } from "./definition";
import { errorText, IMAGE_FOLDERS } from "./outcomes";

// How long the editor waits after the last keystroke before it converts.
export const CONVERT_DELAY_MS = 500;

// One port of the form, as its inputs hold it: a port number is text until
// it is sent.
export interface FormPort {
  host: string;
  container: string;
  protocol: string;
}

export interface FormVariable {
  key: string;
  value: string;
}

// Where a folder is kept, besides a share's ID: on the node each copy runs
// on (a Local folder), or the same on every node of the container's list (a
// Synced folder). A share's ID is a UUID, which neither is.
export const LOCAL = "local";
export const SYNCED = "synced";

// A folder: its path in the container, and where it is kept: LOCAL, SYNCED,
// or the ID of the share whose subfolder keeps it (a Remote folder).
export interface FormFolder {
  path: string;
  keptOn: string;
  // For a Remote folder, the folder in the share; empty for the whole share.
  subfolder: string;
}

// Whether the folder is kept on a share.
export function isRemote(folder: FormFolder): boolean {
  return folder.keptOn !== LOCAL && folder.keptOn !== SYNCED;
}

// The form's fields, as its inputs hold them. A container runs on every
// node (allNodes), or in a number of copies, which waits or moves when its
// node goes away (failover): the form keeps copies and failover while every
// node is chosen, for when the user chooses a number again, and sends
// neither. A container read on every node holds the failover the server
// gives it, MOVE where its file has no Failover=. Its folders are kept on
// the node each copy runs on, on every node of its list, or on a share.
export interface FormFields {
  image: string;
  command: string;
  ports: FormPort[];
  environment: FormVariable[];
  // The number input's value: null while it is empty, or holds no number.
  copies: number | null;
  allNodes: boolean;
  // The IDs of the nodes it may run on; none for any node.
  nodes: string[];
  failover: Failover;
  // Its folders: the Local ones, the Remote ones, then the Synced ones, as
  // the server gives them; then those the user adds.
  folders: FormFolder[];
  // The names of the shared devices it uses.
  devices: string[];
}

// The number of copies the form offers first: a new container's, and one
// on every node's, should the user choose a number.
const FIRST_COPIES = 1;

// The fields of a new container: none filled in, and one copy on any node.
export function blankForm(): FormFields {
  return {
    image: "",
    command: "",
    ports: [],
    environment: [],
    copies: FIRST_COPIES,
    allNodes: false,
    nodes: [],
    failover: Failover.MOVE,
    folders: [],
    devices: [],
  };
}

export function formOf(fields: WorkloadFields): FormFields {
  return {
    image: fields.image,
    command: fields.command,
    ports: fields.ports.map((p) => ({ host: String(p.host), container: String(p.container), protocol: p.protocol })),
    environment: fields.environment.map((e) => ({ key: e.key, value: e.value })),
    copies: fields.allNodes ? FIRST_COPIES : fields.copies,
    allNodes: fields.allNodes,
    nodes: [...fields.nodes],
    failover: fields.failover,
    folders: [
      ...fields.local.map((path) => ({ path, keptOn: LOCAL, subfolder: "" })),
      ...fields.remote.map((r) => ({ path: r.path, keptOn: r.shareId, subfolder: r.subfolder })),
      ...fields.synced.map((path) => ({ path, keptOn: SYNCED, subfolder: "" })),
    ],
    devices: [...fields.devices],
  };
}

// The largest number a port's or the copies' field (uint32) can carry.
const MAX_UINT32 = 0xffff_ffff;

// The fields form holds, for the API; or, when a port number or the number
// of copies is one the API cannot carry, what is wrong with it. Every other
// rule is the server's, and it judges the numbers it is sent.
export function fieldsOf(form: FormFields): WorkloadFields | WorkloadProblem[] {
  const problems: WorkloadProblem[] = [];
  const portNumber = (text: string, port: number, which: string): number => {
    if (text === "") problems.push(problem(`port ${port} has no ${which}`));
    else if (!/^[0-9]+$/.test(text) || Number(text) > MAX_UINT32) {
      problems.push(problem(`port ${port}: the ${which}, "${text}", is not a number`));
    }
    return Number(text);
  };
  const ports = form.ports.map((p, i) => ({
    host: portNumber(p.host, i + 1, "port on the node"),
    container: portNumber(p.container, i + 1, "port in the container"),
    protocol: p.protocol,
  }));
  // Every node has no number of copies.
  let copies = 0;
  if (!form.allNodes) {
    if (form.copies === null) {
      problems.push(problem("the number of copies is empty"));
    } else if (!Number.isInteger(form.copies) || form.copies < 0 || form.copies > MAX_UINT32) {
      problems.push(problem(`${form.copies} is not a number of copies: use a whole number from 1`));
    } else {
      copies = form.copies;
    }
  }
  if (problems.length > 0) return problems;
  return create(WorkloadFieldsSchema, {
    image: form.image,
    command: form.command,
    ports,
    environment: form.environment.map((e) => ({ key: e.key, value: e.value })),
    copies,
    allNodes: form.allNodes,
    nodes: [...form.nodes],
    // A failover has no meaning on every node, where nothing moves, and the
    // server does not use one; a number of copies sends the form's, STAY or
    // MOVE, as the server requires.
    failover: form.allNodes ? Failover.UNSPECIFIED : form.failover,
    local: form.folders.filter((f) => f.keptOn === LOCAL).map((f) => f.path),
    remote: form.folders.filter(isRemote).map((f) => ({ shareId: f.keptOn, subfolder: f.subfolder, path: f.path })),
    synced: form.folders.filter((f) => f.keptOn === SYNCED).map((f) => f.path),
    devices: [...form.devices],
  });
}

// A problem of the fields as a whole, which has no line.
function problem(message: string): WorkloadProblem {
  return create(WorkloadProblemSchema, { line: 0, message });
}

export class WorkloadDraft {
  // The tab showing.
  tab = $state<Tab>("form");
  // The File tab's text: the whole definition.
  file = $state("");
  // The Form tab's fields. The form edits them in place, then calls
  // formEdited.
  form = $state<FormFields>(blankForm());
  // The settings of the file that no field shows, as the file was last read.
  fileOnly = $state.raw<readonly WorkloadSetting[]>([]);
  // What is wrong with the file, as it was last read. While there is
  // anything, the file has no fields, and the Form tab says to fix the file
  // first.
  fileProblems = $state.raw<readonly WorkloadProblem[]>([]);
  // The lines of the file that Homestead ignores, with a note for each, as the
  // file was last read, or as the API gave them for the stored container or the
  // file the fields made. Not problems: they never stop a save.
  ignored = $state.raw<readonly WorkloadProblem[]>([]);
  // The lines the latest read of the file took out, as Homestead refuses
  // them, each with what became of it, until the File tab is edited again.
  leftOut = $state.raw<readonly WorkloadProblem[]>([]);
  // The file those lines leave, which the fields are of, and its ignored
  // lines: it waits while the File tab shows, whose text is never replaced
  // as the user types, and becomes the file once the Form tab shows. Null
  // when none waits.
  #left = $state.raw<{ file: string; ignored: readonly WorkloadProblem[] } | null>(null);
  // The lines of the File tab's text that Homestead refuses, as it was last
  // read: the File tab's problems, as a save of the text would be refused.
  // Like fileProblems, they stay while the user types, until the next read;
  // they go once the Form tab takes the file left.
  #refused = $state.raw<readonly WorkloadProblem[]>([]);
  // What is wrong with the fields, as they were last written to a file.
  // While there is anything, the file is the last one written from fields
  // with none.
  formProblems = $state.raw<readonly WorkloadProblem[]>([]);
  // The tab edited since the other was last brought in step with it; null
  // while the two agree.
  edited = $state<Tab | null>(null);
  // Why the latest conversion failed; cleared as the next one starts.
  error = $state<string | null>(null);
  // The user changed the definition since the editor last loaded or saved
  // it: leaving the editor would lose the change.
  dirty = $state(false);
  // Why the folders of the image last entered could not be read.
  imageError = $state<string | null>(null);

  readonly #client: Client<typeof WorkloadsService>;
  // Each edit, in either tab, and each new definition is a new revision. An
  // answer applies only to the revision it was asked for, so an answer that
  // arrives once the user has edited again never overwrites the newer input.
  #revision = 0;
  // The conversion in flight, and the revision it was asked for.
  #asking: { revision: number; done: Promise<void> } | null = null;
  // The conversion due once the user stops typing.
  #timer: ReturnType<typeof setTimeout> | undefined;
  #closed = false;
  // The paths of the Local folders the image last entered added, which the
  // next image entered takes out again while they are as it added them.
  #offered: string[] = [];

  constructor(client: Client<typeof WorkloadsService>) {
    this.#client = client;
  }

  // The tab showing waits for the conversion of the other tab's edits. Until
  // it answers, the editor does not let the user edit it.
  get outOfDate(): boolean {
    return this.edited !== null && this.edited !== this.tab;
  }

  // What is wrong with the definition on the tab showing.
  get problems(): readonly WorkloadProblem[] {
    return this.#problemsOf(this.tab);
  }

  // Shows tab, and converts at once if it is out of date. The Form tab takes
  // the file its fields are of.
  show(tab: Tab): void {
    this.tab = tab;
    if (tab === "form") this.#takeLeft();
    if (this.outOfDate) void this.#convert();
  }

  // The user typed in the File tab, which now holds text.
  editFile(text: string): void {
    this.file = text;
    this.leftOut = [];
    this.#left = null;
    this.#edited("file");
    this.dirty = true;
  }

  // The user changed the form's fields, in place.
  formEdited(): void {
    this.#edited("form");
    this.dirty = true;
  }

  // A new container's image was entered: the folders it names
  // (WorkloadsService.ImageFolders) become Local folders, in place of those
  // the image entered before added, unless the user changed them. An answer
  // that comes once the image has changed again, or the File tab was edited,
  // is dropped.
  async imageEntered(): Promise<void> {
    const image = this.form.image;
    this.imageError = null;
    if (image === "") return;
    let paths: string[];
    try {
      paths = (await this.#client.imageFolders({ image })).paths;
    } catch (err) {
      const shown = ConnectError.from(err).code !== Code.InvalidArgument;
      if (shown && !this.#closed && this.form.image === image) this.imageError = errorText(err, IMAGE_FOLDERS);
      return;
    }
    if (this.#closed || this.form.image !== image || this.edited === "file") return;
    const kept = this.form.folders.filter((f) => f.keptOn !== LOCAL || !this.#offered.includes(f.path));
    const added = paths.filter((path) => !kept.some((f) => f.path === path));
    this.#offered = added;
    if (kept.length === this.form.folders.length && added.length === 0) return;
    this.form.folders = [...kept, ...added.map((path) => ({ path, keptOn: LOCAL, subfolder: "" }))];
    this.formEdited();
  }

  // Converts at once, after a conversion failed.
  retry(): void {
    void this.#convert();
  }

  // Starts again from a blank container, which leaving loses nothing of.
  blank(): void {
    this.#replaced();
    this.file = "";
    this.form = blankForm();
    this.fileOnly = [];
    this.dirty = false;
  }

  // Starts again from a stored container: its file, and the fields and the
  // settings only in the file and the lines Homestead ignores, that the API
  // read from it.
  load(
    file: string,
    fields: WorkloadFields,
    fileOnly: readonly WorkloadSetting[],
    ignored: readonly WorkloadProblem[],
  ): void {
    this.#replaced();
    this.file = file;
    this.form = formOf(fields);
    this.fileOnly = fileOnly;
    this.ignored = ignored;
    this.dirty = false;
  }

  // Starts again from file, a template or a dropped file, and reads its
  // fields at once.
  loadFile(file: string): void {
    this.#replaced();
    this.file = file;
    this.edited = "file";
    this.dirty = true;
    void this.#convert();
  }

  // The cluster stored the definition: leaving now loses nothing.
  saved(): void {
    this.dirty = false;
  }

  // The file Save sends from the tab showing as it is called: the File tab's
  // text, or the file written from the form's latest fields, once that
  // conversion answers. A switch of tabs meanwhile changes nothing. Null
  // when the fields have problems or the conversion failed, which the editor
  // then shows. The editor disables Save while the tab showing is out of
  // date.
  async fileToSave(): Promise<string | null> {
    if (this.outOfDate) {
      throw new Error("WorkloadDraft.fileToSave: the tab showing is out of date, so the editor disables Save");
    }
    const from = this.tab;
    if (from === "form" && this.edited === "form") {
      await this.#convert();
      if (this.edited !== null) return null;
    }
    return this.#problemsOf(from).length === 0 ? this.file : null;
  }

  // Asks nothing more, and drops every answer: the editor is gone.
  close(): void {
    this.#closed = true;
    clearTimeout(this.#timer);
  }

  // What is wrong with the definition on tab: the file's problems, which
  // leave the form no fields either, then the form's. The File tab's text,
  // while it holds lines Homestead refuses, has those as its problems: a
  // save of it would be refused.
  #problemsOf(tab: Tab): readonly WorkloadProblem[] {
    if (tab === "file" && this.#refused.length > 0) return this.#refused;
    if (tab === "file" || this.fileProblems.length > 0) return this.fileProblems;
    return this.formProblems;
  }

  // The file the fields are of, without the lines Homestead refuses, becomes
  // the file, if one waits.
  #takeLeft(): void {
    if (this.#left === null) return;
    this.file = this.#left.file;
    this.ignored = this.#left.ignored;
    this.#left = null;
    this.#refused = [];
  }

  #edited(tab: Tab): void {
    if (this.edited !== null && this.edited !== tab) {
      throw new Error(
        `WorkloadDraft: the ${tab} tab was edited while the ${this.edited} tab's edits wait to be converted, which the editor does not allow`,
      );
    }
    this.#revision++;
    this.edited = tab;
    clearTimeout(this.#timer);
    this.#timer = setTimeout(() => void this.#convert(), CONVERT_DELAY_MS);
  }

  // A new definition replaces the editor's: nothing waits to be converted,
  // and no answer already asked for applies.
  #replaced(): void {
    clearTimeout(this.#timer);
    this.#revision++;
    this.edited = null;
    this.fileProblems = [];
    this.formProblems = [];
    this.ignored = [];
    this.leftOut = [];
    this.#left = null;
    this.#refused = [];
    this.error = null;
    this.imageError = null;
    this.#offered = [];
  }

  // Brings the tab not edited in step with the edited one. While the
  // conversion of this revision is in flight already, it waits for that one
  // instead of asking again.
  #convert(): Promise<void> {
    clearTimeout(this.#timer);
    const from = this.edited;
    if (from === null || this.#closed) return Promise.resolve();
    const revision = this.#revision;
    if (this.#asking?.revision === revision) return this.#asking.done;
    const done = this.#ask(from, revision).finally(() => {
      if (this.#asking?.revision === revision) this.#asking = null;
    });
    this.#asking = { revision, done };
    return done;
  }

  async #ask(from: Tab, revision: number): Promise<void> {
    this.error = null;
    try {
      if (from === "file") await this.#readFields(revision);
      else await this.#writeFile(revision);
    } catch (err) {
      if (this.#current(revision)) this.error = errorText(err);
    }
  }

  // Reads the form's fields out of the file. The file replaces the form, so
  // the form's problems go, whether the file has problems of its own or not.
  // The fields of a file with lines Homestead refuses are of the file they
  // leave, which the Form tab takes.
  async #readFields(revision: number): Promise<void> {
    const answer = await this.#client.fieldsFromFile({ file: this.file });
    if (!this.#current(revision)) return;
    this.fileProblems = answer.problems;
    this.formProblems = [];
    this.leftOut = answer.leftOut;
    this.#refused = answer.leftOut;
    if (answer.leftOut.length > 0) {
      this.#left = { file: answer.file, ignored: answer.ignored };
      this.ignored = [];
    } else {
      this.ignored = answer.ignored;
    }
    if (answer.problems.length === 0) {
      this.form = formOf(required(answer.fields, "the fields of a file with no problems"));
      this.fileOnly = answer.fileOnly;
    }
    this.edited = null;
    if (this.tab === "form") this.#takeLeft();
  }

  // Writes the file for the form's fields, by editing the file the editor
  // holds.
  async #writeFile(revision: number): Promise<void> {
    const fields = fieldsOf(this.form);
    if (Array.isArray(fields)) {
      this.formProblems = fields;
      this.edited = null;
      return;
    }
    const answer = await this.#client.fileFromFields({ fields, currentFile: this.file });
    if (!this.#current(revision)) return;
    this.formProblems = answer.problems;
    if (answer.problems.length === 0) {
      this.file = answer.file;
      this.ignored = answer.ignored;
    }
    this.edited = null;
  }

  // An answer asked for at revision still applies.
  #current(revision: number): boolean {
    return revision === this.#revision && !this.#closed;
  }
}
