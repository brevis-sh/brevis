import { expect, test } from "@playwright/test";

// The Tokens page needs a console with a login (an open one has nobody to record), so it runs against the same
// second engine as auth.spec.ts (E2E_AUTH_URL; see the e2e job in test.yml).
const URL = process.env.E2E_AUTH_URL;
const USER = process.env.E2E_AUTH_USER ?? "operator";
const PASSWORD = process.env.E2E_AUTH_PASSWORD ?? "";

test.skip(!URL && !process.env.E2E_REQUIRE, "no engine with a credential (E2E_AUTH_URL)");
test.beforeAll(() => {
  if (!URL) throw new Error("E2E_REQUIRE is set and E2E_AUTH_URL is not: the Tokens page would go untested");
});
test.use({ baseURL: URL });

test("tokens: create, rotate, revoke", async ({ page }) => {
  // By id, not by label: the labels are in the page's language.
  await page.goto("/login?next=%2Ftokens");
  await page.locator("#username").fill(USER);
  await page.locator("#password").fill(PASSWORD);
  await page.locator("form button[type=submit]").click();
  await expect(page).toHaveURL(/\/tokens$/);

  const name = `e2e-${Date.now()}`;
  await page.getByRole("button", { name: "New token" }).click();
  const dialog = page.locator("dialog[open]");
  await dialog.locator("#tk-name").fill(name);
  const owner = dialog.locator("#tk-owner");
  test.skip((await owner.locator("option").count()) === 0, "precondition absent: no gateway is known to this engine");
  await dialog.getByRole("button", { name: "Create token" }).click();

  // The secret is shown once, in full, and is gone once the dialog closes.
  const secret = dialog.locator("code");
  await expect(secret).toHaveText(/^brv_/);
  const value = (await secret.textContent())!;
  await dialog.getByRole("button", { name: "Done" }).click();
  await expect(page.locator("dialog[open]")).toHaveCount(0);
  await expect(page.locator("main")).not.toContainText(value);

  const row = page.locator("main tbody tr", { hasText: name });
  await expect(row).toContainText("Active");

  await row.getByRole("button", { name: "Rotate", exact: true }).click();
  await page.locator("dialog[open]").getByRole("button", { name: "Rotate token" }).click();
  const next = (await page.locator("dialog[open] code").textContent())!;
  expect(next).toMatch(/^brv_/);
  expect(next).not.toBe(value);
  await page.locator("dialog[open]").getByRole("button", { name: "Done" }).click();
  await expect(row).toContainText("Rotating until");

  await row.getByRole("button", { name: "Revoke", exact: true }).click();
  await page.locator("dialog[open]").getByRole("button", { name: "Revoke token" }).click();
  await expect(row).toContainText("Revoked");
});

// An mcp token names no service, so this one needs no gateway and no API to be known to the engine: the case
// above skips where there is none, and this one does not. The whole life of a token, to the row being gone.
test("tokens: an mcp token is created, revoked and deleted", async ({ page }) => {
  await page.goto("/login?next=%2Ftokens");
  await page.locator("#username").fill(USER);
  await page.locator("#password").fill(PASSWORD);
  await page.locator("form button[type=submit]").click();
  await expect(page).toHaveURL(/\/tokens$/);

  const name = `e2e-mcp-${Date.now()}`;
  await page.getByRole("button", { name: "New token" }).click();
  const dialog = page.locator("dialog[open]");
  await dialog.locator("#tk-name").fill(name);
  await dialog.locator("#tk-kind").selectOption("mcp");
  await dialog.locator("input[type=checkbox]").first().check();
  await dialog.getByRole("button", { name: "Create token" }).click();
  await expect(dialog.locator("code")).toHaveText(/^brv_/);
  await dialog.getByRole("button", { name: "Done" }).click();
  await expect(page.locator("dialog[open]")).toHaveCount(0);

  const row = page.locator("main tbody tr", { hasText: name });
  const menu = row.getByRole("group").locator("summary");
  await expect(row).toContainText("Active");

  // A token in force is revoked, never deleted: its menu does not offer it.
  await menu.click();
  await expect(row.getByRole("button", { name: "Delete", exact: true })).toHaveCount(0);
  await row.getByRole("button", { name: "Revoke", exact: true }).click();
  await page.locator("dialog[open] #tk-confirm").fill(name);
  await page.locator("dialog[open]").getByRole("button", { name: "Revoke token" }).click();
  await expect(row).toContainText("Revoked");

  // Revoked, the one thing left is to delete it. Nothing to type: the token is already dead.
  await menu.click();
  await expect(row.getByRole("button", { name: "Revoke", exact: true })).toHaveCount(0);
  await row.getByRole("button", { name: "Delete", exact: true }).click();
  const confirm = page.locator("dialog[open]");
  await expect(confirm).toContainText(name);
  await expect(confirm.locator("input")).toHaveCount(0);
  await confirm.getByRole("button", { name: "Delete token" }).click();
  await expect(page.locator("dialog[open]")).toHaveCount(0);
  await expect(row).toHaveCount(0);

  // Gone for good, not hidden by this page's state.
  await page.reload();
  await expect(page.getByRole("button", { name: "New token" })).toBeVisible();
  await expect(page.locator("main tbody tr", { hasText: name })).toHaveCount(0);
});
