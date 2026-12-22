import { test, expect } from "@playwright/test";
import { dev, idle, row, start, uniq } from "./helpers";

// A notification or a <hub>/s/<id> link opens the session on the page this
// browser shows chats on (the 統括 page or the session list) and keeps the
// View that is picked; an address that names a View wins.
test("a notification and a session link keep the 統括 page and the View", async ({ page, request, context }) => {
  const mine = uniq("link-in"), other = uniq("link-out");
  const a = await start(request, `${mine} session\n@say inside the view`, { project: mine });
  const b = await start(request, `${other} session\n@say outside the view`, { project: other });
  await idle(request, a.sid);
  await idle(request, b.sid);
  await expect.poll(async () => (await row(request, a.sid))?.project, { timeout: 20_000 }).toBe(mine);
  const name = uniq("リンク");
  const r = await request.post("/api/views", { data: { name, projects: [mine] } });
  expect(r.ok()).toBeTruthy();
  const view: string = (await r.json()).id;

  // On the 統括 page, the View picked by hand.
  await page.goto(`/#/o/${dev}/${a.sid}`);
  await expect(page.locator(".chat-wrap").getByText("inside the view").first()).toBeVisible();
  await page.waitForFunction((id) => JSON.parse(localStorage.getItem("ccdash.views") || "[]").some((v: { id: string }) => v.id === id), view);
  await page.locator("#viewbtn").click();
  await page.locator(".view-row").filter({ hasText: name }).click();
  await expect(page).toHaveURL(new RegExp(`\\?view=${view}#/o/`));
  const sw = context.serviceWorkers()[0] ?? await context.waitForEvent("serviceworker");

  // A tapped notification (the service worker's notificationclick).
  await sw.evaluate((u) => (self as unknown as { openNotification(u: string): Promise<unknown> }).openNotification(u), `/#/go/${dev}/${b.sid}`);
  await expect(page).toHaveURL(new RegExp(`\\?view=${view}#/o/${dev}/${b.sid}$`));
  await expect(page.locator(".chat-wrap").getByText("outside the view").first()).toBeVisible();
  await expect(page.locator("#toast")).toContainText("入っていません");

  // A session link (ccdash mcp's url) in a fresh window: the same page and View.
  const fresh = await context.newPage();
  await fresh.goto(`/s/${a.sid}`);
  await expect(fresh).toHaveURL(new RegExp(`\\?view=${view}#/o/${dev}/${a.sid}$`));
  await expect(fresh.locator(".chat-wrap").getByText("inside the view").first()).toBeVisible();

  // Used the session list last: links land there.
  await fresh.goto(`/?view=${view}#/s`);
  await fresh.locator(`.srow[data-sid="${a.sid}"]`).first().waitFor();
  await fresh.goto(`/s/${a.sid}`);
  await expect(fresh).toHaveURL(new RegExp(`\\?view=${view}#/d/${dev}/s/${a.sid}$`));

  // A link that names a View opens in it.
  await fresh.goto(`/s/${b.sid}?view=all`);
  await expect(fresh).toHaveURL(new RegExp(`\\?view=all#/d/${dev}/s/${b.sid}$`));
  await expect(fresh.locator("#viewbtn")).toContainText("すべて");
  await fresh.close();
});
