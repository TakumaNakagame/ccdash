import { test, expect } from "@playwright/test";
import { chatURL, idle, row, start, uniq } from "./helpers";

test("a View narrows the list, stays in the URL and shows what it hides", async ({ page, request, context }) => {
  const mine = uniq("view-in"), other = uniq("view-out"), name = uniq("View");
  const a = await start(request, `${mine} session\n@say inside`, { project: mine });
  const b = await start(request, `${other} session\n@say which?\n@mcp set_status {"status":"answer","note":"pick one"}`, { project: other });
  await idle(request, a.sid);
  await expect.poll(async () => (await row(request, b.sid))?.attention, { timeout: 20_000 }).toBe("needs_you");
  await expect.poll(async () => (await row(request, a.sid))?.project, { timeout: 20_000 }).toBe(mine);

  await page.goto("/#/s");
  await expect(page.locator(`.srow[data-sid="${a.sid}"]`).first()).toBeVisible();
  await expect(page).toHaveURL(/\?view=all#\/s$/); // always there, 「すべて」 too

  // Make one in the editor.
  await page.locator("#viewbtn").click();
  await page.getByRole("button", { name: "View を編集" }).click();
  await page.getByRole("button", { name: "新しい View" }).click();
  await page.getByLabel("View の名前").fill(name);
  await page.locator(".view-projects label").filter({ hasText: mine }).click();
  await page.getByRole("button", { name: "保存" }).click();
  await page.locator(".view-row").filter({ hasText: name }).waitFor();
  await page.locator("#dlg").getByRole("button", { name: "閉じる" }).click();

  await page.locator("#viewbtn").click();
  await page.locator(".view-row").filter({ hasText: name }).click();
  await expect(page.locator("#viewbtn")).toContainText(name);
  const inRow = page.locator(`.srow[data-sid="${a.sid}"]`), outRow = page.locator(`.srow[data-sid="${b.sid}"]`);
  await expect(inRow.first()).toBeVisible();
  await expect(outRow).toHaveCount(0);
  await expect(page.locator("#viewhidden")).toContainText("ほか");
  await expect(page).toHaveTitle(new RegExp(`\\+\\d+\\) ${name}`));
  const url = page.url();
  expect(url).toMatch(/\?view=v[0-9a-f]+#\/s$/);

  // Every page keeps it: the decisions page, a reload, and a new window
  // opened from the saved address or from the bare one.
  await page.goto(url.replace("#/s", "#/inbox"));
  await expect(page.getByText("ほかの View に")).toBeVisible();
  await page.reload();
  await expect(page.locator("#viewbtn")).toContainText(name);
  const again = await context.newPage();
  await again.goto("/");
  await expect(again).toHaveURL(new RegExp(`\\?view=${new URL(url).searchParams.get("view")}`));
  // A chat outside the View still opens, and doesn't change it.
  await again.evaluate((h) => { location.hash = h; }, chatURL(b.sid).slice(1));
  await expect(again.locator(".chat-wrap").getByText("which?").first()).toBeVisible();
  await expect(again.locator("#viewbtn")).toContainText(name);
  await again.close();

  // The search says what it did not show.
  await page.goto(url);
  await page.getByLabel("絞り込み").fill(other);
  await page.getByRole("button", { name: "すべてから探す" }).click();
  await expect(outRow.first()).toBeVisible();
  await expect(page).toHaveURL(/\?view=all/);

  // An address whose View was deleted shows everything.
  const id = new URL(url).searchParams.get("view")!;
  const { views } = await (await request.get("/api/views")).json();
  await request.post("/api/views", { data: { ...views.find((v: { id: string }) => v.id === id), deleted: true } });
  await page.goto("/#/");
  await page.goto(url);
  await expect(page.locator("#viewbtn")).toContainText("すべて");
  await expect(inRow.first()).toBeVisible();
});
