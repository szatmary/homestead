// The page end to end, against two real daemons (spec §16). A new cluster is
// open until an admin password is set, so the page needs no login at first:
// the Nodes page's row for the cluster's first node, and its page at a
// phone's width; a second node's join,
// pending on the Overview with the code that homestead join printed, then
// approved; and Settings' cluster CA fingerprint. Then the red banner sets the first password, which leads to
// Login; logged in, Settings makes an API token, as an open cluster makes
// none; and the setup code that homestead reset-password prints sets a new
// password, through the Setup form.

import { randomBytes } from "node:crypto";
import { init, resetPassword, status } from "./cli";
import { expect, test } from "./fixtures";

// The daemon samples its usage every 5 seconds (nodeinfo.SampleInterval).
const USAGE_LIMIT_MS = 15_000;

// A token's plaintext: 32 random bytes in unpadded base64url (auth.NewOpaque).
const TOKEN = /^[A-Za-z0-9_-]{43}$/;

// Login's note once a password is set, from the banner or the Setup form.
const PASSWORD_SET = "The password is set. Log in with it.";

test("a new cluster is managed through the open page, then given a password, and a new one", async ({
  page,
  cluster,
  startJoin,
}) => {
  // Each run makes its own passwords, so none is written down.
  const firstPassword = randomBytes(18).toString("base64url");
  const newPassword = randomBytes(18).toString("base64url");
  // A node's row on the Nodes page: the row that holds the link to its page.
  const nodeRow = (id: string) => page.locator(".row").filter({ has: page.locator(`a[href="#/nodes/${id}"]`) });
  const area = (name: string) => page.getByRole("navigation", { name: "Areas" }).getByRole("link", { name });
  const noPasswordBanner = page.getByRole("region", { name: "No password" });
  const logOut = page.getByRole("button", { name: "Log out" });
  const loginHeading = page.getByRole("heading", { name: "Log in to Homestead" });

  async function logIn(password: string): Promise<void> {
    await expect(loginHeading).toBeVisible();
    await page.getByLabel("Password").fill(password);
    await page.getByRole("button", { name: "Log in" }).click();
  }

  await test.step("homestead init makes the leader a new cluster, with no password", async () => {
    expect(await init(cluster.leader)).toBe(
      "This node is the first member of a new cluster, and leads it.\n" +
        "Its web page, at this node's port, needs no password until you set one there.\n",
    );
  });
  const leader = await status(cluster.leader);

  await test.step("the page opens with no login, under the No password banner, with no Log out", async () => {
    await page.goto("/");
    await expect(noPasswordBanner).toBeVisible();
    await expect(logOut).toHaveCount(0);
  });

  await test.step("the Nodes page shows this node as leader, with its CPU, memory and disk", async () => {
    await area("Nodes").click();
    const row = nodeRow(leader.id);
    await expect(row).toContainText("leader");
    await expect(row).toContainText(/CPU: \d+%/, { timeout: USAGE_LIMIT_MS });
    await expect(row).toContainText(/Memory: \d+(\.\d)?[BKMGTPE] of \d+(\.\d)?[BKMGTPE]/);
    await expect(row).toContainText(/Disk use: \d+%/);
  });

  // This node's own disks and GPU, not the fixtures': a Mac's long mounts
  // must not widen the page.
  await test.step("the leader's page fits a phone, with its last hour under each figure", async () => {
    const wide = page.viewportSize();
    if (wide === null) throw new Error("the page has no viewport size to return to");
    await nodeRow(leader.id).getByRole("link").click();
    await page.setViewportSize({ width: 360, height: 800 });
    const usage = page.getByRole("region", { name: "Usage" });
    await expect(usage.getByRole("img", { name: /^CPU over the last hour, \d+% to \d+%$/ })).toBeVisible();
    // Run in the page, whose DOM the e2e types leave out.
    const overflow = await page.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth");
    expect(overflow).toBe(0);
    await page.setViewportSize(wide);
  });

  // By address: a join with none would find the owner's cluster on the LAN
  // too.
  const joining = startJoin(cluster.joiner, cluster.leader.address);

  const joinCode = await test.step("the joining node is a pending banner on the Overview, with the code homestead join printed", async () => {
    await area("Overview").click();
    const code = await joining.code();
    await expect(page.getByText(/^Waiting for approval: /)).toHaveText(new RegExp(`^Waiting for approval: .+, code ${code}$`));
    return code;
  });

  await test.step("approving it ends the banner and gives it a row on the Nodes page", async () => {
    await page.getByRole("button", { name: /^Review / }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByText(joinCode, { exact: true })).toBeVisible();
    await dialog.getByRole("button", { name: "Approve" }).click();
    expect(await joining.outcome()).toEqual({
      ending: "exit status 0",
      stdout: expect.stringContaining("Approved: this node is a member of the cluster."),
    });
    const joiner = await status(cluster.joiner);
    await expect(page.getByText(/^Waiting for approval: /)).toHaveCount(0);
    await area("Nodes").click();
    await expect(nodeRow(joiner.id)).toBeVisible();
  });

  await test.step("Settings shows the cluster CA fingerprint that homestead status shows", async () => {
    await page.getByRole("link", { name: "Settings" }).click();
    const certificates = page.getByRole("region", { name: "Certificates" });
    await expect(certificates.getByText(leader.caFingerprint, { exact: true })).toBeVisible();
  });

  await test.step("Set password, from the banner, sets the first password and leads to Login", async () => {
    await noPasswordBanner.getByRole("button", { name: "Set password" }).click();
    const dialog = page.getByRole("dialog", { name: "Set password" });
    await dialog.getByLabel("New password", { exact: true }).fill(firstPassword);
    await dialog.getByLabel("New password, again").fill(firstPassword);
    await dialog.getByRole("button", { name: "Set password" }).click();
    await expect(loginHeading).toBeVisible();
    await expect(page.getByRole("status")).toHaveText(PASSWORD_SET);
  });

  await test.step("logging in with it shows Log out, and no banner", async () => {
    await logIn(firstPassword);
    await expect(logOut).toBeVisible();
    await expect(noPasswordBanner).toHaveCount(0);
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

  const setupCode = await test.step("homestead reset-password prints a setup code", () => resetPassword(cluster.leader));

  await test.step("the Setup form, with that code and a new password, leads to Login", async () => {
    // The page shows the Setup form while a setup code is outstanding, from
    // when it is opened.
    await page.reload();
    await expect(page.getByRole("heading", { name: "Reset the password" })).toBeVisible();
    await page.getByLabel("Setup code").fill(setupCode);
    await page.getByLabel("New password", { exact: true }).fill(newPassword);
    await page.getByLabel("New password, again").fill(newPassword);
    await page.getByRole("button", { name: "Set the password" }).click();
    await expect(loginHeading).toBeVisible();
    await expect(page.getByRole("status")).toHaveText(PASSWORD_SET);
  });

  await test.step("the new password logs in, and the old one is refused", async () => {
    // The new one first: after a refusal the daemon makes the address wait
    // before its next attempt (auth.Limiter).
    await logIn(newPassword);
    await expect(logOut).toBeVisible();
    await logOut.click();
    await expect(page.getByRole("status")).toHaveText("You are logged out.");
    await logIn(firstPassword);
    await expect(page.getByRole("alert")).toHaveText(/^Wrong password\./);
  });
});
