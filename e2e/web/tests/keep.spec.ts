import { test, expect, type Page } from "@playwright/test";
import { barAction, dev, idle, row, start, uniq } from "./helpers";

// The View, and the page chats open on (統括 or the session list), change
// only when the operator picks them: the terminal, the way back, a reload,
// other pages, a new tab and a session-list address keep both.
test("the 統括 page and the View stay through the terminal, a reload, other pages and a new tab", async ({ page, request, context }) => {
  const mine = uniq("keep");
  const { sid } = await start(request, `${mine} session\n@say kept here`, { project: mine });
  await idle(request, sid);
  await expect.poll(async () => (await row(request, sid))?.project, { timeout: 20_000 }).toBe(mine);
  const name = uniq("キープ");
  const r = await request.post("/api/views", { data: { name, projects: [mine] } });
  expect(r.ok()).toBeTruthy();
  const view: string = (await r.json()).id;
  const chat = `#/o/${dev}/${sid}`;
  const re = (s: string) => s.replace(/[\\^$.*+?()[\]{}|/#]/g, "\\$&");
  const at = (p: Page, hash: string) => expect(p).toHaveURL(new RegExp(`${re(`?view=${view}${hash}`)}$`));

  await page.goto(`/${chat}`);
  await expect(page.locator(".chat-wrap").getByText("kept here").first()).toBeVisible();
  await page.waitForFunction((id) => JSON.parse(localStorage.getItem("ccdash.views") || "[]").some((v: { id: string }) => v.id === id), view);
  await page.locator("#viewbtn").click();
  await page.locator(".view-row").filter({ hasText: name }).click();
  await at(page, chat);

  // The terminal opens on the 統括 page, and its チャット leads back there.
  await barAction(page, "ターミナル");
  await at(page, `${chat}/term`);
  await expect(page.locator(".xterm")).toBeVisible();
  await expect(page.locator("#orchlink")).toHaveClass(/on/);
  await page.getByRole("link", { name: "チャット", exact: true }).first().click();
  await at(page, chat);

  // A reload.
  await page.reload();
  await at(page, chat);
  await expect(page.locator("#viewbtn")).toContainText(name);

  // A session-list address (a card, a crumb, a restart row) stays on 統括.
  await page.evaluate((h) => { location.hash = h; }, `#/d/${dev}/s/${sid}`);
  await at(page, chat);

  // Other pages and back.
  for (const other of ["#/tasks", "#/grid", "#/inbox", "#/"]) {
    await page.evaluate((h) => { location.hash = h; }, other);
    await at(page, other);
    await expect(page.locator("#viewbtn")).toContainText(name);
    await page.goBack();
    await at(page, chat);
  }

  // A new tab from a session-list bookmark.
  const tab = await context.newPage();
  await tab.goto(`/#/d/${dev}/s/${sid}`);
  await at(tab, chat);
  await expect(tab.locator("#viewbtn")).toContainText(name);

  // Picking the session list switches: its chats open there from now on.
  await tab.evaluate(() => { location.hash = "#/s"; });
  await at(tab, "#/s");
  await tab.evaluate((h) => { location.hash = h; }, `#/d/${dev}/s/${sid}`);
  await at(tab, `#/d/${dev}/s/${sid}`);
  await expect(tab.locator("#viewbtn")).toContainText(name);
  await tab.close();
});
