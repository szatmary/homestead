// The command-line tool, run as a user runs it beside a daemon: init, status,
// join and reset-password, each through the local socket in the daemon's data
// directory (--data-dir). Each wait is bounded, and each error carries what
// the tool printed.

import { execFile, spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { EventEmitter } from "node:events";
import { BINARY, type Node } from "./cluster";

// How long a command that answers at once may take.
const COMMAND_LIMIT_MS = 30_000;
// How long homestead join may take to print its code, and to end once the
// join is approved or interrupted.
const JOIN_LIMIT_MS = 30_000;

function homestead(args: string[]): Promise<string> {
  return new Promise((resolve, reject) => {
    execFile(BINARY, args, { timeout: COMMAND_LIMIT_MS }, (err, stdout, stderr) => {
      if (err === null) resolve(stdout);
      else reject(new Error(`homestead ${args.join(" ")} failed: ${err.message}\nstdout:\n${stdout}\nstderr:\n${stderr}`));
    });
  });
}

// The first group of pattern's match in output, which command printed.
function printed(command: string, output: string, pattern: RegExp, what: string): string {
  const found = pattern.exec(output)?.[1];
  if (found === undefined) throw new Error(`homestead ${command} printed no ${what}:\n${output}`);
  return found;
}

// homestead init: makes node's daemon the first member of a new cluster, and
// returns what it printed.
export function init(node: Node): Promise<string> {
  return homestead(["init", "--data-dir", node.dataDir]);
}

// homestead reset-password on a member: returns the setup code it printed,
// which the page's Setup form takes with a new admin password.
export async function resetPassword(node: Node): Promise<string> {
  const output = await homestead(["reset-password", "--data-dir", node.dataDir]);
  return printed("reset-password", output, /^Setup code: (\S+)$/m, "setup code");
}

export interface Status {
  id: string;
  caFingerprint: string;
}

// homestead status of a member: its node ID and its cluster CA's
// fingerprint, as it printed them.
export async function status(node: Node): Promise<Status> {
  const output = await homestead(["status", "--data-dir", node.dataDir]);
  return {
    id: printed("status", output, /^This node: .* \((\S+)\), a MEMBER$/m, "member's ID"),
    caFingerprint: printed("status", output, /^Cluster CA fingerprint: (\S+)$/m, "cluster CA fingerprint"),
  };
}

// homestead join, which runs until the join is approved, refused or
// interrupted.
export class Join {
  private readonly child: ChildProcessWithoutNullStreams;
  private stdout = "";
  private stderr = "";
  // How the command ended, once it has.
  private ending: string | null = null;
  private readonly changed = new EventEmitter();

  // Starts homestead join on node's daemon, through the member at address.
  constructor(node: Node, address: string) {
    this.child = spawn(BINARY, ["join", "--data-dir", node.dataDir, address]);
    this.child.stdout.setEncoding("utf8").on("data", (text: string) => {
      this.stdout += text;
      this.changed.emit("change");
    });
    this.child.stderr.setEncoding("utf8").on("data", (text: string) => {
      this.stderr += text;
    });
    this.child.on("error", (err) => this.end(`the error ${err.message}`));
    this.child.on("close", (code, signal) => this.end(code === null ? `signal ${signal}` : `exit status ${code}`));
  }

  // Records how the command ended: the first of its error and its close,
  // which may both come.
  private end(how: string): void {
    if (this.ending !== null) return;
    this.ending = how;
    this.changed.emit("change");
  }

  private transcript(): string {
    return `\nstdout:\n${this.stdout}\nstderr:\n${this.stderr}`;
  }

  // Resolves with what found returns once it is not undefined, looking each
  // time the command prints or ends. Rejects if the command ends first, or
  // after JOIN_LIMIT_MS.
  private until<T>(what: string, found: () => T | undefined): Promise<T> {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        stop();
        reject(new Error(`homestead join: ${what} did not happen within ${JOIN_LIMIT_MS} ms${this.transcript()}`));
      }, JOIN_LIMIT_MS);
      const stop = (): void => {
        clearTimeout(timer);
        this.changed.off("change", look);
      };
      const look = (): void => {
        const value = found();
        if (value !== undefined) {
          stop();
          resolve(value);
        } else if (this.ending !== null) {
          stop();
          reject(new Error(`homestead join ended, with ${this.ending}, before ${what}${this.transcript()}`));
        }
      };
      this.changed.on("change", look);
      look();
    });
  }

  // The six-digit join code the command printed.
  code(): Promise<string> {
    return this.until("it printed its join code", () => /^Join code: (\d{6})$/m.exec(this.stdout)?.[1]);
  }

  // How the command ended, and what it printed to stdout, once it has ended.
  async outcome(): Promise<{ ending: string; stdout: string }> {
    const ending = await this.until("it ended", () => this.ending ?? undefined);
    return { ending, stdout: this.stdout };
  }

  // Interrupts the command, as Ctrl-C does, if it is still running, and
  // waits for it to end. If it does not end, it is killed, and stop fails.
  async stop(): Promise<void> {
    if (this.ending !== null) return;
    this.child.kill("SIGINT");
    try {
      await this.outcome();
    } catch (err) {
      this.child.kill("SIGKILL");
      throw err;
    }
  }
}
