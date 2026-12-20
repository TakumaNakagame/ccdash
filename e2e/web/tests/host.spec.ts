import { test, expect } from "@playwright/test";
import { api, dev, env, row, start, uniq, work } from "./helpers";

// What the operator does with a host (a device) rather than one session:
// start sessions, its settings, notes, tasks, usage, restart, update, login.

test("a session started from the new-session dialog runs and opens its chat", async ({ page }) => {
  await page.goto("/#/");
  await page.getByRole("button", { name: "新規セッション" }).first().click();
  const dlg = page.locator("#dlg");
  await expect(dlg.getByRole("heading", { name: "新規セッション" })).toBeVisible();
  await dlg.locator("input.mono").fill(work);
  await dlg.getByPlaceholder(/最初の指示/).fill("from the dialog\n@say hello from the dialog");
  await dlg.getByRole("button", { name: "ここで claude を起動" }).click();
  await expect(page).toHaveURL(new RegExp(`#/d/${dev}/[ps]/`));
  await expect(page.getByText("hello from the dialog").first()).toBeVisible();
});

test("a model and effort picked in the new-session dialog reach claude", async ({ page, request }) => {
  await page.goto("/#/");
  await page.getByRole("button", { name: "新規セッション" }).first().click();
  const dlg = page.locator("#dlg");
  await dlg.locator("input.mono").fill(work);
  await dlg.getByPlaceholder(/最初の指示/).fill("picked a model\n@say on haiku");
  await dlg.getByLabel("モデル", { exact: true }).selectOption("haiku");
  await dlg.getByLabel("effort", { exact: true }).selectOption("low");
  await dlg.getByRole("button", { name: "ここで claude を起動" }).click();
  // The chat opens on the PTY (…/p/<key>) and moves to …/s/<session id>
  // once claude has registered.
  await expect(page).toHaveURL(new RegExp(`#/d/${dev}/s/`));
  const sid = decodeURIComponent(page.url().split("/s/")[1]);
  await expect.poll(async () => (await row(request, sid))?.model ?? "", { timeout: 20_000 }).toBe("haiku");
  await expect(page.getByText("on haiku").first()).toBeVisible();
});

test("the devices page lists the device and opens its sessions", async ({ page }) => {
  await page.goto("/#/");
  const device = page.locator(".list .item").filter({ hasText: "web-dev" });
  await expect(device).toBeVisible();
  await expect(device.locator(".dot.on")).toBeVisible();
  await device.locator(".title").click();
  await expect(page).toHaveURL(new RegExp(`#/d/${dev}$`));
});

test("the device's settings are shown read-only", async ({ page }) => {
  await page.goto(`/#/d/${dev}`);
  await page.getByText("端末の設定（閲覧のみ）").click();
  const box = page.locator("details.settings-box");
  const approve = box.locator(".item").filter({ hasText: "Approval blocking" });
  await expect(approve).toBeVisible();
  await expect(approve.locator(".chip")).toHaveText("ON");
  await expect(box).toContainText("ハブからは変更できません");
});

test("the common note is edited from the device settings and kept by the host", async ({ page, request }) => {
  const note = uniq("common note");
  await page.goto(`/#/d/${dev}`);
  await page.getByText("端末の設定（閲覧のみ）").click();
  await page.locator("details.settings-box .brief-entry").filter({ hasText: "共通の注意" }).getByRole("button", { name: "編集" }).click();
  const dlg = page.locator("#dlg");
  await dlg.getByLabel("共通の注意").fill(note);
  await dlg.getByRole("button", { name: "保存" }).click();
  try {
    await expect.poll(async () => (await (await request.get(api("/api/brief-common"))).json())?.brief ?? "").toBe(note);
  } finally {
    // Every orchestrated start gets the note: leave none behind.
    await request.put(api("/api/brief-common"), { data: { brief: "" } });
  }
});

test("an outside sender's label and colour are edited from the device settings", async ({ page, request }) => {
  const label = uniq("G").slice(0, 20);
  await page.goto(`/#/d/${dev}`);
  await page.getByText("端末の設定（閲覧のみ）").click();
  await page.locator("details.settings-box .brief-entry").filter({ hasText: "外部の送り手" }).getByRole("button", { name: "編集" }).click();
  const dlg = page.locator("#dlg");
  const row = dlg.locator(".sender-row").filter({ hasText: "grok" });
  await row.getByLabel("表示名").fill(label);
  await row.getByLabel("色").fill("#22c55e");
  await row.getByRole("button", { name: "保存" }).click();
  await expect.poll(async () => {
    const list: { name: string; label: string; color: string }[] = await (await request.get(api("/api/senders"))).json();
    const g = list.find((x) => x.name === "grok");
    return `${g?.label} ${g?.color}`;
  }).toBe(`${label} #22c55e`);
  // No token is ever on this page.
  await expect(dlg).not.toContainText("ccdx_");
  await expect(dlg).toContainText("ccdash sender");
});

test("a task shows in the task list and is marked done there", async ({ page, request }) => {
  const title = uniq("task from e2e");
  const r = await request.post(api("/api/tasks"), { data: { title, plan: "today" } });
  expect(r.ok()).toBeTruthy();
  const id: number = (await r.json()).id;
  await page.goto(`/#/tasks/${dev}`);
  const task = page.locator(".task").filter({ hasText: title }).first();
  await expect(task).toBeVisible();
  await task.getByRole("button", { name: "完了にする" }).click();
  await expect.poll(async () => (await (await request.get(api(`/api/tasks/${id}`))).json())?.status).toBe("done");
  await expect(page.locator(".task").filter({ hasText: title }).first().locator(".task-title.fin")).toBeVisible();
});

test("usage figures render for the device", async ({ page, request }) => {
  const { sid } = await start(request, "usage\n@say one\n@say two");
  await expect.poll(async () => (await (await request.get(api(`/api/sessions/${sid}/usage`))).json())?.total?.messages ?? 0, { timeout: 20_000 }).toBeGreaterThan(0);
  await page.goto(`/#/d/${dev}`);
  const card = page.locator(".usage-card");
  await expect(card).toBeVisible();
  await expect(card).toContainText("7 日間");
  await expect(card).toContainText("tok");
});

test("a scheduled restart is a small mark that opens what it waits for", async ({ page, request }) => {
  // A session busy for the whole test holds the restart back, so the shared
  // collector (every spec's) never actually restarts.
  const { sid } = await start(request, "keeps the collector busy\n@sleep 50s\n@say done");
  await expect.poll(async () => (await row(request, sid))?.status).toBe("active");
  const pending = async () => (await (await request.get(api("/api/restart"))).json())?.pending ?? false;
  try {
    await page.goto(`/#/d/${dev}`);
    await page.getByTitle("この端末の ccdash collector を再起動（ホスト中のセッションは自動で再開）").click();
    const dlg = page.locator("#dlg");
    await expect(dlg.getByRole("heading", { name: "この端末の ccdash を再起動しますか？" })).toBeVisible();
    await dlg.getByRole("button", { name: "作業が終わったら再起動" }).click();
    await expect.poll(pending).toBe(true);
    const mark = page.locator("#restartmark");
    await expect(mark).toContainText(/再起動待ち \d+/);
    await mark.click();
    await expect(dlg.getByRole("heading", { name: "ccdash は再起動待ちです" })).toBeVisible();
    await expect(dlg.locator(`.restart-rows a[href$="/s/${sid}"]`)).toContainText("作業中");
    // Right now asks once more, naming what is cut off — and goes back.
    await dlg.getByRole("button", { name: "今すぐ再起動…" }).click();
    await expect(dlg.getByRole("heading", { name: "作業の途中でも、今すぐ再起動しますか？" })).toBeVisible();
    await expect(dlg.locator(`.restart-rows a[href$="/s/${sid}"]`)).toBeVisible();
    await expect(dlg).toContainText("続きを自動で頼みます");
    await dlg.getByRole("button", { name: "戻る" }).click();
    await dlg.getByRole("button", { name: "予約を取り消す" }).click();
    await expect.poll(pending).toBe(false);
    await expect(mark).toBeHidden();
  } finally {
    await request.delete(api("/api/restart"));
  }
});

test("what a restart did is in the mark until it is looked at", async ({ page, request }) => {
  const at = new Date().toISOString();
  await page.route("**/api/devices", async (route) => {
    const r = await route.fetch();
    const ds = await r.json();
    ds[0].restart = { pending: false, waiting: [], busy: [], hosted: 2, result: { at, done: true, resumed: 1,
      continued: [{ session_id: "s-went-on", num: 7, title: "went on", why: "作業中", kind: "work" }],
      failed: [{ session_id: "s-lost", num: 8, title: "lost one", why: "フォルダがありません" }] } };
    await route.fulfill({ json: ds });
  });
  await page.goto("/#/");
  const mark = page.locator("#restartmark");
  await expect(mark).toContainText("失敗 1");
  await mark.click();
  await expect(page.locator("#dlg")).toContainText("続きを頼んだ 1 件");
  await expect(page.locator("#dlg")).toContainText("フォルダがありません");
  await page.locator("#dlg").getByRole("button", { name: "閉じる" }).click();
  await expect(mark).toBeHidden();
});

test("the update chip opens the update dialog without installing", async ({ page, request }) => {
  // Whether a newer release exists depends on GitHub: the device list the
  // page reads says one does, and an update request never leaves the page.
  const st = await (await request.get(api("/api/update"))).json();
  expect(st.current).toBeTruthy();
  await page.route("**/api/devices", async (route) => {
    const res = await route.fetch();
    const ds = await res.json();
    for (const d of ds) if (d.id === dev && d.update) Object.assign(d.update, { available: true, latest: "v99.0.0", running: false, installed: "" });
    await route.fulfill({ response: res, json: ds });
  });
  let posted = false;
  await page.route(`**/api/d/${dev}/api/update`, (route) => {
    if (route.request().method() === "POST") { posted = true; return route.abort(); }
    return route.continue();
  });
  await page.goto("/#/");
  const device = page.locator(".list .item").filter({ hasText: "web-dev" });
  await device.getByRole("button", { name: "更新 v99.0.0" }).click();
  const dlg = page.locator("#dlg");
  await expect(dlg.getByRole("heading", { name: "web-dev の ccdash を更新しますか？" })).toBeVisible();
  await expect(dlg).toContainText(`${st.current} → v99.0.0`);
  await dlg.getByRole("button", { name: "やめる" }).click();
  await expect(dlg).toBeHidden();
  expect(posted).toBe(false);
});

test("a logged-out machine's bar signs Claude Code in again", async ({ page, request }) => {
  // Its own hub and collector (FAKECLAUDE_LOGGED_OUT=1): signing in changes
  // the machine's state, which no other spec may see.
  const hub = env("CCDASH_LOGIN_HUB");
  const loginDev = env("CCDASH_LOGIN_DEV");
  await page.goto(`${hub}/#/`);
  const bar = page.locator("#loginbar");
  await expect(bar).toContainText("Claude Code のログインが切れています");
  await bar.getByRole("button", { name: "ログインし直す" }).click();
  const dlg = page.locator("#dlg");
  await expect(dlg.locator(".login-url")).toContainText("claude.ai/oauth/authorize");
  await dlg.getByPlaceholder("コードを貼り付け").fill("FAKECODE-12345678");
  await dlg.getByRole("button", { name: "送る" }).click();
  await expect(dlg.locator(".login-ok")).toBeVisible({ timeout: 30_000 });
  await expect.poll(async () => (await (await request.get(`${hub}/api/d/${loginDev}/api/login`)).json())?.expired ?? true).toBe(false);
});
