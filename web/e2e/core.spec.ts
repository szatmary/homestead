// The page end to end, against two real daemons (spec §16): setup, login and
// the overview on a new cluster's first node; a second node's join, pending
// with the code that homestead join printed, then approved; and Settings' API
// token and cluster CA fingerprint.

import { randomBytes } from "node:crypto";
import { init, status } from "./cli";
import { expect, test } from "./fixtures";

// The daemon samples its usage every 5 seconds (nodeinfo.SampleInterval).
const USAGE_LIMIT_MS = 15_000;

// A token's plaintext: 32 random bytes in unpadded base64url (auth.NewOpaque).
const TOKEN = /^[A-Za-z0-9_-]{43}$/;

test("a new cluster is set up, joined and managed through the page", async ({ page, cluster, startJoin }) => {
  // Each run makes its own password, so none is written down.
  const password = randomBytes(18).toString("base64url");
  const nodeRow = (id: string) => page.locator(`a[href="#/nodes/${id}"]`);

  const setupCode = await test.step("homestead init makes the leader a new cluster", () => init(cluster.leader));
  const leader = await status(cluster.leader);

  await test.step("setup sets the admin password", async () => {
    await page.goto("/");
    await expect(page.getByRole("heading", { name: "Set up Homestead" })).toBeVisible();
    await page.getByLabel("Setup code").fill(setupCode);
    await page.getByLabel("New password", { exact: true }).fill(password);
    await page.getByLabel("New password, again").fill(password);
    await page.getByRole("button", { name: "Set the password" }).click();
  });

  await test.step("login opens the overview", async () => {
    await expect(page.getByRole("heading", { name: "Log in to Homestead" })).toBeVisible();
    await expect(page.getByRole("status")).toHaveText("The password is set. Log in with it.");
    await page.getByLabel("Password").fill(password);
    await page.getByRole("button", { name: "Log in" }).click();
  });

  await test.step("the overview shows this node as leader, with its CPU, memory and disk", async () => {
    const row = nodeRow(leader.id);
    await expect(row).toContainText("leader");
    await expect(row).toContainText(/CPU \d+%/, { timeout: USAGE_LIMIT_MS });
    await expect(row).toContainText(/MEM \d+(\.\d)?[BKMGTPE]\/\d+(\.\d)?[BKMGTPE]/);
    await expect(row).toContainText(/DISK \d+%/);
  });

  const joining = startJoin(cluster.joiner, cluster.leader.address);

  const joinCode = await test.step("the joining node is a pending banner with the code homestead join printed", async () => {
    const code = await joining.code();
    await expect(page.getByText(/^Waiting for approval: /)).toHaveText(new RegExp(`^Waiting for approval: .+, code ${code}$`));
    return code;
  });

  await test.step("approving it turns it into a node row", async () => {
    await page.getByRole("button", { name: /^Review / }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByText(joinCode, { exact: true })).toBeVisible();
    await dialog.getByRole("button", { name: "Approve" }).click();
    expect(await joining.outcome()).toEqual({
      ending: "exit status 0",
      stdout: expect.stringContaining("Approved: this node is a member of the cluster."),
    });
    const joiner = await status(cluster.joiner);
    await expect(nodeRow(joiner.id)).toBeVisible();
    await expect(page.getByText(/^Waiting for approval: /)).toHaveCount(0);
  });

  await test.step("Settings creates an API token and shows it once", async () => {
    await page.getByRole("link", { name: "Settings" }).click();
    const tokens = page.getByRole("region", { name: "API tokens" });
    await tokens.getByLabel("Token name").fill("e2e");
    await tokens.getByRole("button", { name: "Create the token" }).click();
    const created = page.getByRole("dialog", { name: "Token e2e created" });
    const plaintext = await created.locator("code").innerText();
    expect(plaintext).toMatch(TOKEN);
    await created.getByRole("button", { name: "Done" }).click();
    // The page drops the token as its dialog closes, a moment after Done.
    await expect.poll(() => page.content()).not.toContain(plaintext);
    await expect(tokens.getByRole("cell", { name: "e2e", exact: true })).toBeVisible();
    // The API never returns a token again, so a new page lists it without it.
    await page.reload();
    await expect(tokens.getByRole("cell", { name: "e2e", exact: true })).toBeVisible();
    expect(await page.content()).not.toContain(plaintext);
  });

  await test.step("Settings shows the cluster CA fingerprint that homestead status shows", async () => {
    const certificates = page.getByRole("region", { name: "Certificates" });
    await expect(certificates.getByText(leader.caFingerprint, { exact: true })).toBeVisible();
  });
});
