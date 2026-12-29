// The container editor's definition (spec §6.8): its file, on the File tab,
// and the form's fields, on the Form tab, kept in step as the user edits
// either. The page has no quadlet code of its own: WorkloadsService reads
// the fields out of a file (FieldsFromFile), and writes the file for the
// fields (FileFromFields) by editing the file the editor holds, so that every
// line no field names stays as it was. FieldsFromFile reads a file with lines
// Homestead refuses without them, and gives the file they leave: the Form
// tab is that file's, so the editor takes it once the Form tab shows. A
// value typed for a secret, or a file chosen for one, stays in the form, in
// the browser, and goes out only with Create or Update (secretValues).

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
import { contractError, required } from "./api";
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

// One environment variable of the form: a plain one, with its value, or, with
// its Secret box ticked, one that takes its value from a secret. Such a row
// names its secret, and holds the new value typed for it, if any, which only
// Create and Update send (secretValues): the page never shows a value once
// saved, nor sends one to the calls that turn the form into a file and back.
export interface FormVariable {
  key: string;
  // A plain variable's value; a secret's new value as typed, empty to keep
  // the value it holds.
  value: string;
  // The Secret box.
  secret: boolean;
  // The secret a ticked row names: one the file names, or one the user
  // picked; or NEW_VALUE, for one named after the container and the
  // variable (secretOf).
  secretName: string;
}

// The secret a ticked row names when the user types its value in: the
// container's own, called <container>/<variable>, as the file is written.
export const NEW_VALUE = "";

// The name of the secret the ticked row v names, in the container called
// container.
export function secretOf(v: FormVariable, container: string): string {
  return v.secretName === NEW_VALUE ? `${container}/${v.key}` : v.secretName;
}

// One secret file of the form: the secret the container gets as a read-only
// file at path.
export interface FormSecretFile {
  path: string;
  // The stored name; NEW_VALUE for a row not yet saved, whose secret is named
  // after the container and the path (fileSecretOf).
  secretName: string;
  // Octal text as shown, e.g. "0400".
  mode: string;
  // A chosen file, kept until Create or Update sends its bytes.
  upload: { name: string; bytes: Uint8Array } | null;
}

// The name of the secret the file row f names, in the container called
// container.
export function fileSecretOf(f: FormSecretFile, container: string): string {
  return f.secretName === NEW_VALUE ? `${container}${f.path}` : f.secretName;
}

// The mode a new file row starts with: private to the container's user.
export const NEW_FILE_MODE = "0400";

// The names of the secrets that a new row would take from another by
// accident, in the container called container: the name that an unsaved row
// derives (secretOf, fileSecretOf) and another row names already, as a saved
// row does whose path or key has changed. Rows that name one secret because
// the user picked it network folder it.
function takenNames(form: FormFields, container: string): string[] {
  const variables = form.environment.filter((v) => v.secret);
  const rows = [...variables, ...form.secretFiles];
  const named = new Set(rows.map((r) => r.secretName).filter((name) => name !== NEW_VALUE));
  const derived = [
    ...variables.filter((v) => v.secretName === NEW_VALUE).map((v) => secretOf(v, container)),
    ...form.secretFiles.filter((f) => f.secretName === NEW_VALUE).map((f) => fileSecretOf(f, container)),
  ];
  return [...new Set(derived.filter((name) => named.has(name)))];
}

// The new values the form holds, by the name of the secret each is for, in
// the container called container: those typed in ticked variables, and the
// files chosen. And the names that no value is kept for: those a new row
// would take from another (takenNames), and those of secrets given two
// values, as a name holds one: two variables, or two files, that differ, or a
// variable and a file.
function newValues(form: FormFields, container: string) {
  const typed = new Map<string, string>();
  const uploads = new Map<string, NonNullable<FormSecretFile["upload"]>>();
  const twice = new Set<string>();
  for (const v of form.environment) {
    if (!v.secret || v.value === "") continue;
    const name = secretOf(v, container);
    const given = typed.get(name);
    if (given !== undefined && given !== v.value) twice.add(name);
    typed.set(name, v.value);
  }
  for (const f of form.secretFiles) {
    if (f.upload === null) continue;
    const name = fileSecretOf(f, container);
    const given = uploads.get(name);
    if (typed.has(name) || (given !== undefined && !sameBytes(given.bytes, f.upload.bytes))) twice.add(name);
    uploads.set(name, f.upload);
  }
  const taken = takenNames(form, container);
  for (const name of taken) twice.delete(name);
  for (const name of [...taken, ...twice]) {
    typed.delete(name);
    uploads.delete(name);
  }
  const clashes = [...taken.map((name) => `${name} is in use`), ...Array.from(twice, givenTwice)];
  return { typed, uploads, clashes };
}

function sameBytes(a: Uint8Array, b: Uint8Array): boolean {
  return a.length === b.length && a.every((byte, i) => byte === b[i]);
}

// Whether a row of form takes its secret's name from the container's, which a
// New value or a new file row does.
function takesName(form: FormFields): boolean {
  return (
    form.environment.some((v) => v.secret && v.secretName === NEW_VALUE) ||
    form.secretFiles.some((f) => f.secretName === NEW_VALUE)
  );
}

// Whether form holds a new value for a secret.
function holdsValue(form: FormFields): boolean {
  return form.environment.some((v) => v.secret && v.value !== "") || form.secretFiles.some((f) => f.upload !== null);
}

// Forgets the values typed and the files chosen for form's secrets.
function forgetValues(form: FormFields): void {
  for (const v of form.environment) if (v.secret) v.value = "";
  for (const f of form.secretFiles) f.upload = null;
}

// What the form says of a secret that two rows give different values.
function givenTwice(name: string): string {
  return `${name} is given two different values`;
}

// Where a folder is kept, besides a network folder's ID: on the node each copy runs
// on (a Local folder), or the same on every node of the container's list (a
// Cluster folder). A network folder's ID is a UUID, which neither is.
export const LOCAL = "local";
export const CLUSTER = "cluster";
// The type of a folder kept on a network folder, as the form's type select names it;
// keptOn holds the network folder's ID.
export const NETWORK = "network";

// A folder: its path in the container, and where it is kept: LOCAL, CLUSTER,
// or the ID of the whole network folder that keeps it (a Network folder), which the
// container may only read (readOnly, false for any other).
export interface FormFolder {
  path: string;
  keptOn: string;
  readOnly: boolean;
}

// The folder's type: LOCAL, CLUSTER, or NETWORK when it is kept on a network folder.
export function folderType(folder: FormFolder): string {
  return isNetwork(folder) ? NETWORK : folder.keptOn;
}

// Whether the folder is kept on a network folder.
export function isNetwork(folder: FormFolder): boolean {
  return folder.keptOn !== LOCAL && folder.keptOn !== CLUSTER;
}

// The form's fields, as its inputs hold them. A container runs on every
// node (allNodes), or in a number of copies, which waits or moves when its
// node goes away (failover): the form keeps copies and failover while every
// node is chosen, for when the user chooses a number again, and sends
// neither. A container read on every node holds the failover the server
// gives it, MOVE where its file has no Failover=. Its folders are kept on
// the node each copy runs on, on every node of its list, or on a network folder.
export interface FormFields {
  image: string;
  command: string;
  ports: FormPort[];
  environment: FormVariable[];
  secretFiles: FormSecretFile[];
  // The number input's value: null while it is empty, or holds no number.
  copies: number | null;
  allNodes: boolean;
  // The IDs of the nodes it may run on; none for any node.
  nodes: string[];
  failover: Failover;
  // Its folders: the Local ones, the Network ones, then the Cluster ones, as
  // the server gives them; then those the user adds.
  folders: FormFolder[];
  // The names of the shared devices it uses.
  devices: string[];
  // Whether its logs are kept.
  keepLogs: boolean;
  // Its group; empty for none.
  group: string;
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
    secretFiles: [],
    copies: FIRST_COPIES,
    allNodes: false,
    nodes: [],
    failover: Failover.MOVE,
    folders: [],
    devices: [],
    keepLogs: false,
    group: "",
  };
}

// The form of fields, as the API gives them: a variable that names a secret
// comes with no value (public.proto, WorkloadEnv).
export function formOf(fields: WorkloadFields): FormFields {
  return {
    image: fields.image,
    command: fields.command,
    ports: fields.ports.map((p) => ({ host: String(p.host), container: String(p.container), protocol: p.protocol })),
    environment: fields.environment.map((e) => {
      if (e.secret === "") return { key: e.key, value: e.value, secret: false, secretName: NEW_VALUE };
      if (e.value !== "") throw contractError(`the variable ${e.key} names a secret and has a value`);
      return { key: e.key, value: "", secret: true, secretName: e.secret };
    }),
    secretFiles: fields.secretFiles.map((f) => ({
      path: f.path,
      secretName: f.secret,
      mode: f.mode.toString(8).padStart(4, "0"),
      upload: null,
    })),
    copies: fields.allNodes ? FIRST_COPIES : fields.copies,
    allNodes: fields.allNodes,
    nodes: [...fields.nodes],
    failover: fields.failover,
    folders: [
      ...fields.local.map((path) => ({ path, keptOn: LOCAL, readOnly: false })),
      ...fields.network.map((r) => ({ path: r.path, keptOn: r.networkFolderId, readOnly: r.readOnly })),
      ...fields.cluster.map((path) => ({ path, keptOn: CLUSTER, readOnly: false })),
    ],
    devices: [...fields.devices],
    keepLogs: fields.keepLogs,
    group: fields.group,
  };
}

// The largest mode a file may have.
const MAX_MODE = 0o777;

// The largest number a port's or the copies' field (uint32) can carry.
const MAX_UINT32 = 0xffff_ffff;

// The fields form holds, for the API, in the container called container,
// whose name a new value's secret takes; or, when a port number, a file's
// mode or the number of copies is one the API cannot carry, or a new secret
// has no container's name to take, what is wrong with it. Every other rule
// is the server's, and it judges the numbers and the names it is sent. A
// variable or a file that names a secret goes with its name and never a
// value.
export function fieldsOf(form: FormFields, container: string): WorkloadFields | WorkloadProblem[] {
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
  const secretFiles = form.secretFiles.map((f, i) => {
    const mode = Number.parseInt(f.mode, 8);
    if (!/^[0-7]+$/.test(f.mode) || mode > MAX_MODE) {
      problems.push(problem(`file ${i + 1}: the mode, "${f.mode}", is not octal up to 0777`));
    }
    return { path: f.path, secret: fileSecretOf(f, container), mode };
  });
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
  if (container === "" && takesName(form)) {
    problems.push(problem("name the container first: new secrets take its name"));
  }
  problems.push(...newValues(form, container).clashes.map(problem));
  if (problems.length > 0) return problems;
  return create(WorkloadFieldsSchema, {
    image: form.image,
    command: form.command,
    ports,
    environment: form.environment.map((e) =>
      e.secret ? { key: e.key, secret: secretOf(e, container) } : { key: e.key, value: e.value },
    ),
    secretFiles,
    copies,
    allNodes: form.allNodes,
    nodes: [...form.nodes],
    // A failover has no meaning on every node, where nothing moves, and the
    // server does not use one; a number of copies sends the form's, STAY or
    // MOVE, as the server requires.
    failover: form.allNodes ? Failover.UNSPECIFIED : form.failover,
    local: form.folders.filter((f) => f.keptOn === LOCAL).map((f) => f.path),
    network: form.folders.filter(isNetwork).map((f) => ({ networkFolderId: f.keptOn, path: f.path, readOnly: f.readOnly })),
    cluster: form.folders.filter((f) => f.keptOn === CLUSTER).map((f) => f.path),
    devices: [...form.devices],
    keepLogs: form.keepLogs,
    group: form.group,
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
  // The container's name, which the secret of a New value row takes
  // (secretOf): a stored container's, or a new one's as the user names it.
  name = $state("");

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

  // The draft of the container called name: empty for a new one, not yet
  // named.
  constructor(client: Client<typeof WorkloadsService>, name: string) {
    this.#client = client;
    this.name = name;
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

  // Names the new container, as its Name box does. The secret of a New
  // value or new file row takes the name, so the file is written again while
  // the form holds one and the file is the form's: not while the File tab's edits
  // wait to be read, nor while the file has problems, as the form is then of
  // an older file.
  rename(name: string): void {
    this.name = name;
    if (takesName(this.form) && this.edited !== "file" && this.fileProblems.length === 0) this.formEdited();
  }

  // The new values of the form's secrets, by the secret's name, as Create and
  // Update take them: a value typed in UTF-8, a chosen file's bytes as they
  // are. Throws if two rows' secrets clash (newValues): the form names that as
  // a problem, which stops a save from the Form tab, but the File tab saves
  // the last file the form wrote.
  secretValues(): Record<string, Uint8Array> {
    const { typed, uploads, clashes } = newValues(this.form, this.name);
    if (clashes.length > 0) throw new Error(clashes.join("; "));
    const encoder = new TextEncoder();
    return Object.fromEntries([
      ...Array.from(typed, ([name, value]) => [name, encoder.encode(value)] as const),
      ...Array.from(uploads, ([name, upload]) => [name, upload.bytes] as const),
    ]);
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
    this.form.folders = [...kept, ...added.map((path) => ({ path, keptOn: LOCAL, readOnly: false }))];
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

  // The cluster stored the definition and the new values: leaving now loses
  // nothing. The form never shows a value once saved, and each New value and
  // new file row names the secret it was saved as.
  saved(): void {
    this.dirty = false;
    for (const v of this.form.environment) if (v.secret) v.secretName = secretOf(v, this.name);
    for (const f of this.form.secretFiles) f.secretName = fileSecretOf(f, this.name);
    forgetValues(this.form);
  }

  // The file Save sends from the tab showing as it is called: the File tab's
  // text, or the file written from the form's latest fields, once that
  // conversion answers. While the form holds a new value for a secret, the
  // File tab's latest text is read first, so that the form holds that file's
  // fields: a value goes only with a file that names its secret
  // (secretValues). A switch of tabs meanwhile changes nothing. Null when the
  // definition has problems or the conversion failed, which the editor then
  // shows. The editor disables Save while the tab showing is out of date.
  async fileToSave(): Promise<string | null> {
    if (this.outOfDate) {
      throw new Error("WorkloadDraft.fileToSave: the tab showing is out of date, so the editor disables Save");
    }
    const from = this.tab;
    if (this.edited === from && (from === "form" || holdsValue(this.form))) {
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
  // no answer already asked for applies, and no value typed or file chosen
  // for a secret carries over to it.
  #replaced(): void {
    forgetValues(this.form);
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
      // A value typed or a file chosen stays with the secret it was for, while
      // the file names that secret.
      const { typed, uploads } = newValues(this.form, this.name);
      const form = formOf(required(answer.fields, "the fields of a file with no problems"));
      for (const v of form.environment) {
        const value = v.secret ? typed.get(v.secretName) : undefined;
        if (value !== undefined) v.value = value;
      }
      for (const f of form.secretFiles) f.upload = uploads.get(f.secretName) ?? null;
      this.form = form;
      this.fileOnly = answer.fileOnly;
    }
    this.edited = null;
    if (this.tab === "form") this.#takeLeft();
  }

  // Writes the file for the form's fields, by editing the file the editor
  // holds.
  async #writeFile(revision: number): Promise<void> {
    const fields = fieldsOf(this.form, this.name);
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
