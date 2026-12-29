import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { ImagesServiceListResponseSchema, RecipeBuild_State, RecipeBuildSchema, RecipeSchema } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureRecipe, fixtureTransport, type FixtureOverrides } from "../testing/fixtures";

function renderRecipe(recipes: FixtureOverrides["recipes"] = {}, images: FixtureOverrides["images"] = {}) {
  location.hash = "#/images/home%2Fdashboard";
  render(App, { props: { clients: createClients(fixtureTransport(undefined, { recipes, images })) } });
}

const button = () => screen.findByRole("button", { name: "Build and deploy" });

// A Build that is queued, and ends as built, or not, after writing one line.
function builds(state: RecipeBuild_State, error = "") {
  return async function* () {
    yield { event: { case: "queued" as const, value: create(RecipeBuildSchema, { state: RecipeBuild_State.RUNNING }) } };
    yield { event: { case: "output" as const, value: new TextEncoder().encode("STEP 2/2: COPY\n") } };
    yield {
      event: { case: "build" as const, value: create(RecipeBuildSchema, { tag: "abc1234", state, error }) },
    };
  };
}

afterEach(() => {
  location.hash = "";
});

describe("Recipe", () => {
  it("shows files, commits and log", async () => {
    renderRecipe();
    expect(await screen.findByRole("heading", { name: "home/dashboard" })).toBeTruthy();
    expect(await screen.findByText("ssh://git@nuc-office.local:7422/home/dashboard")).toBeTruthy();
    expect(await screen.findByText(/FROM docker.io\/library\/nginx/)).toBeTruthy();
    expect(screen.getByText("Add the chart page")).toBeTruthy();
    expect(screen.getByText("3f9c2a1")).toBeTruthy();
    expect(await screen.findByText(/STEP 1\/2/)).toBeTruthy();
    expect(screen.getByText("built", { exact: false, selector: "p" }).textContent).toContain("1.5");
    expect(screen.queryByText(/Host key/)).toBeNull();
  });

  it("shows the host key of an SSH source", async () => {
    const external = create(RecipeSchema, {
      name: "home/dashboard",
      url: "git@git.example:home/dashboard",
      external: true,
      hostKeyFingerprint: "SHA256:abcd",
    });
    renderRecipe({ list: () => ({ recipes: [external] }), commits: () => ({}) });
    expect(await screen.findByText("SHA256:abcd")).toBeTruthy();
    expect(screen.getByText("Never built")).toBeTruthy();
    expect(screen.getByText("No files")).toBeTruthy();
  });

  it("lists a binary file without showing it", async () => {
    renderRecipe();
    const name = await screen.findByText("logo.png");
    expect(screen.getByText("4.2 KB")).toBeTruthy();
    await fireEvent.click(name);
    expect(await screen.findByText("Not shown")).toBeTruthy();
  });

  it.each([
    [["web", "worker"], "Deployed to 2"],
    [[], "Built, not used"],
  ])("builds then deploys to %j", async (containers, said) => {
    const calls: string[] = [];
    const build = builds(RecipeBuild_State.BUILT);
    renderRecipe({
      build: (req) => {
        calls.push(`build ${req.name}`);
        return build();
      },
      deploy: (req) => {
        calls.push(`deploy ${req.name} ${req.tag}`);
        return { containers };
      },
    });
    await fireEvent.click(await button());
    expect(await screen.findByText(said)).toBeTruthy();
    expect(screen.getByText(/STEP 2\/2/)).toBeTruthy();
    expect(calls).toEqual(["build home/dashboard", "deploy home/dashboard abc1234"]);
  });

  it("does not deploy a failed build", async () => {
    const deploy = vi.fn(() => ({}));
    renderRecipe({ build: builds(RecipeBuild_State.FAILED, "exit status 1"), deploy });
    await fireEvent.click(await button());
    expect(await screen.findByText("exit status 1")).toBeTruthy();
    expect(screen.getByText("failed", { exact: false, selector: "p" })).toBeTruthy();
    expect(deploy).not.toHaveBeenCalled();
  });

  it("says why when a deploy fails", async () => {
    renderRecipe({
      build: builds(RecipeBuild_State.BUILT),
      deploy: () => {
        throw new ConnectError("web: this container changed since you opened it", Code.Aborted);
      },
    });
    await fireEvent.click(await button());
    expect(await screen.findByText("web: this container changed since you opened it")).toBeTruthy();
  });

  it("shows the image a build pushed", async () => {
    let listed = create(ImagesServiceListResponseSchema, { recipes: ["home/dashboard"] });
    const build = builds(RecipeBuild_State.BUILT);
    renderRecipe(
      {
        build: () => {
          listed = create(ImagesServiceListResponseSchema, {
            recipes: listed.recipes,
            images: [{ repository: "home/dashboard", tag: "abc1234" }],
          });
          return build();
        },
        deploy: () => ({}),
      },
      { list: () => listed },
    );
    await fireEvent.click(await button());
    expect(await screen.findByRole("button", { name: "Remove home/dashboard:abc1234" })).toBeTruthy();
  });

  it("has no editing control", async () => {
    renderRecipe({}, { list: () => ({ recipes: ["home/dashboard"] }) });
    await screen.findByText(/FROM docker.io/);
    const page = document.querySelector("main")!;
    expect([...page.querySelectorAll("button, input, textarea, select, [contenteditable]")].map((c) => c.textContent)).toEqual(
      ["Build and deploy"],
    );
  });

  it("says when there is no such recipe", async () => {
    renderRecipe({ list: () => ({ recipes: [create(RecipeSchema, { ...fixtureRecipe(), name: "other" })] }) });
    expect(await screen.findByText("No such recipe.")).toBeTruthy();
  });
});
