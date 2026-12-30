import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { JobsServiceRemoveRequest, JobsServiceRunRequest } from "../../gen/homestead/v1/public_pb";
import { createClients } from "../../lib/api";
import { fixtureJobs, fixtureTransport, type FixtureOverrides } from "../../testing/fixtures";
import JobsSection from "./JobsSection.svelte";

function renderJobs(jobs: FixtureOverrides["jobs"] = {}) {
  const clients = createClients(fixtureTransport(undefined, { jobs }));
  render(JobsSection, { props: { jobs: clients.jobs } });
}

async function row(name: string): Promise<HTMLElement> {
  return (await screen.findByText(name)).closest("li") as HTMLElement;
}

describe("JobsSection", () => {
  it("says there are no jobs, and how to make one", async () => {
    renderJobs({ list: () => ({}) });
    expect(await screen.findByText("No jobs yet.")).toBeTruthy();
    expect(screen.getByText(/homestead job set/).tagName).toBe("CODE");
  });

  it("shows a job's call, next run and last result, with its buttons", async () => {
    renderJobs();
    const job = await row("check-images");
    expect(job.textContent).toContain("ImagesService/Check");
    expect(job.textContent).toContain("0 4 * * * Europe/Paris");
    expect(job.textContent).toMatch(/Next: \d{4}-/);
    expect(job.textContent).toMatch(/Last: done \d{4}-.*3 image updates/);
    for (const name of ["Run check-images now", "Pause check-images", "Remove check-images"]) {
      expect(within(job).getByRole("button", { name })).toBeTruthy();
    }
  });

  it("shows a paused job with its request and Resume", async () => {
    renderJobs();
    const job = await row("nightly-restart");
    expect(job.textContent).toContain('{"name":"db"}');
    expect(job.textContent).toContain("Next: paused");
    expect(job.textContent).toContain("Last: never");
    expect(within(job).getByRole("button", { name: "Resume nightly-restart" })).toBeTruthy();
    expect(within(job).queryByRole("button", { name: "Pause nightly-restart" })).toBeNull();
  });

  it("runs a job, and lists the jobs again", async () => {
    const run = vi.fn((_req: JobsServiceRunRequest) => ({}));
    const list = vi.fn(() => ({ jobs: fixtureJobs() }));
    renderJobs({ run, list });
    await fireEvent.click(await screen.findByRole("button", { name: "Run check-images now" }));
    await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(2));
    expect(run.mock.calls[0]?.[0]).toMatchObject({ name: "check-images" });
  });

  it("says why a call failed", async () => {
    renderJobs({
      run: () => {
        throw new ConnectError("running", Code.FailedPrecondition);
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Run check-images now" }));
    expect((await screen.findByRole("alert")).textContent).toBe("running");
  });

  it("asks before removing a job", async () => {
    const remove = vi.fn((_req: JobsServiceRemoveRequest) => ({}));
    renderJobs({ remove });
    await fireEvent.click(await screen.findByRole("button", { name: "Remove check-images" }));
    expect(screen.getByRole("dialog", { name: "Remove check-images?" })).toBeTruthy();
    expect(remove).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0]?.[0]).toMatchObject({ name: "check-images" });
  });
});
