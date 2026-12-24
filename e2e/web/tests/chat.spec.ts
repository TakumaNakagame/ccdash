import { test, expect } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { api, barAction, chatURL, env, idle, menu, row, sessionOfKey, start, uniq, work } from "./helpers";

// What the operator does inside one session's chat: read it, organize it,
// look at its files and its terminal.

test("an open chat clears the session's NEW mark after the dwell", async ({ page, request }) => {
  // The reply lands a second or more after the row was made (seen_at is in
  // whole seconds), so the session is NEW when the chat opens.
  const { sid } = await start(request, "seen check\n@sleep 1500ms\n@say something new");
  await expect.poll(async () => {
    const r = await row(request, sid);
    return r?.status === "idle" && !!r.unseen;
  }, { timeout: 20_000 }).toBe(true);
  await page.goto(chatURL(sid));
  const fresh = page.locator(".term-bar .chip.new");
  await expect(fresh).toBeVisible();
  // SEEN_DWELL_MS (3 s) of looking, then the chip goes and the row is seen.
  await expect(fresh).toBeHidden({ timeout: 15_000 });
  await expect.poll(async () => !!(await row(request, sid))?.unseen, { timeout: 10_000 }).toBe(false);
});

test("a tool call is headed by its description and opens to the command", async ({ page, request }) => {
  const { sid } = await start(request, "tool head\n@tool Bash {\"command\":\"ls -la /srv/e2e\",\"description\":\"List the served files\"}\n@say listed them");
  await page.goto(chatURL(sid));
  const call = page.locator("details.tool").filter({ hasText: "List the served files" }).first();
  await expect(call).toBeVisible();
  await expect(call.locator("summary .targ")).toHaveText("List the served files");
  await expect(call.locator("summary")).not.toContainText("ls -la");
  await call.locator("summary").click();
  await expect(call).toContainText("ls -la /srv/e2e");
});

test("a conversation whose first read fails is read again", async ({ page, request }) => {
  const { sid } = await start(request, "flaky read\n@say here all along");
  await idle(request, sid);
  let failed = 0;
  await page.route(/\/transcript\?mode=tail/, (route) => failed++ ? route.continue() : route.abort());
  await page.goto(chatURL(sid));
  // Nothing new happens in the session: only the retry can bring it.
  await expect(page.locator(".chat-wrap").getByText("here all along", { exact: true })).toBeVisible();
  expect(failed).toBeGreaterThan(1);
});

test("a large screenshot doesn't leave the chat empty while claude works", async ({ page, request }) => {
  // The prompt line and Claude Code's record of it are each larger than the
  // tail the chat reads.
  const { sid } = await start(request, "look at this\n@screenshot 450\n@sleep 15s");
  await expect.poll(async () => {
    const r = await request.get(api(`/api/sessions/${sid}/transcript?mode=stat`));
    return r.ok() ? (await r.json()).size : 0;
  }, { timeout: 20_000 }).toBeGreaterThan(900 << 10);
  await page.goto(chatURL(sid));
  const chat = page.locator(".chat-wrap");
  await expect(chat.getByText("see the screenshot")).toBeVisible();
  await expect(chat.locator(".working-line")).toBeVisible();
  await expect(chat.getByText("まだメッセージがありません。")).toHaveCount(0);
});

test("an older collector's window with nothing to show is widened", async ({ page, request }) => {
  const { sid } = await start(request, "old tail\n@say still here");
  await idle(request, sid);
  // What a collector before v1.9.0 answered: only Claude Code's own records.
  const rec = Buffer.from('{"type":"api-request-blob"}\n').toString("base64");
  await page.route(/\/transcript\?mode=stat/, (route) => route.fulfill({ json: { mtime: "2026-12-20T00:00:00Z", size: 600_000 } }));
  await page.route(/\/transcript\?mode=tail/, (route) => route.fulfill({ json: { mtime: "2026-12-20T00:00:00Z", size: 600_000, data: rec } }));
  await page.goto(chatURL(sid));
  await expect(page.locator(".chat-wrap").getByText("still here", { exact: true })).toBeVisible();
});

test("a failed read of the conversation is not shown as an empty chat", async ({ page, request }) => {
  const { sid } = await start(request, "unreadable\n@say readable again");
  await idle(request, sid);
  await page.route(/\/transcript\?mode=/, (route) => route.fulfill({ status: 502, body: "device offline" }));
  await page.goto(chatURL(sid));
  const chat = page.locator(".chat-wrap");
  await expect(chat.getByText("会話を取得できませんでした")).toBeVisible();
  await expect(chat.getByText("まだメッセージがありません。")).toHaveCount(0);
  await page.unroute(/\/transcript\?mode=/);
  await expect(chat.getByText("readable again", { exact: true })).toBeVisible();
  await expect(chat.getByText("会話を取得できませんでした")).toHaveCount(0);
});

test("the status line shows what claude's statusLine reported", async ({ page, request }) => {
  const { sid } = await start(request, "status line\n@statusline {\"cost\":{\"total_cost_usd\":1.25},\"rate_limits\":{\"five_hour\":{\"used_percentage\":42}}}\n@say status sent");
  // The collector keeps the latest status per session ({data, at}; nothing
  // before the first one).
  await expect.poll(async () => {
    const r = await request.get(api(`/api/sessions/${sid}/statusline`));
    return r.ok() ? JSON.parse((await r.text()) || "null")?.data?.cost?.total_cost_usd : undefined;
  }, { timeout: 20_000 }).toBe(1.25);
  await page.goto(chatURL(sid));
  await expect(page.getByText("5h 42%").first()).toBeVisible();
  await expect(page.locator(".st-cost").first()).toContainText("1.25");
});

test("pin and watch later from the session menu", async ({ page, request }) => {
  const { sid } = await start(request, "organize me\n@say organized");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await (await menu(page)).getByRole("button", { name: "ピン留め", exact: true }).click();
  await expect.poll(async () => (await row(request, sid))?.favorite ?? false).toBe(true);
  await (await menu(page)).getByRole("button", { name: "あとで見る", exact: true }).click();
  await expect.poll(async () => (await row(request, sid))?.later ?? false).toBe(true);
  // The list shows both: the pin on the row, the row in the あとで見る block.
  // Seen first: an unread row goes to the 新着 band instead (the chat marks
  // it seen only after a 3 s dwell, which the clicks above may not reach).
  await request.post(api(`/api/sessions/${sid}/seen`));
  await expect.poll(async () => { const r = await row(request, sid); return r ? !!r.unseen : true; }).toBe(false); // left out when false
  await page.goto("/#/s");
  const listed = page.locator(`.srow[data-sid="${sid}"]`).first();
  await expect(listed).toBeVisible();
  await expect(listed.locator(".pin")).toBeVisible();
  await expect(page.locator(".bucket.later").first()).toBeVisible();
});

test("the title button generates a title with claude -p", async ({ page, request }) => {
  const { sid } = await start(request, "needs a better title\n@say untitled so far");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await (await menu(page)).getByRole("button", { name: "タイトルを自動生成" }).click();
  await expect.poll(async () => (await row(request, sid))?.gen_title ?? "", { timeout: 30_000 }).toMatch(/^fake title/);
  await expect(page.locator(".term-bar").getByText(/fake title/).first()).toBeVisible();
});

test("a session put into a project from the menu, and the project's note saved from its band", async ({ page, request }) => {
  const project = uniq("proj");
  const { sid } = await start(request, "project member\n@say in a project");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await (await menu(page)).getByRole("button", { name: "プロジェクトに入れる…" }).click();
  const picker = page.locator("#dlg");
  await picker.getByPlaceholder("プロジェクトを検索、または新しい名前を入力").fill(project);
  await picker.getByRole("button", { name: `「${project}」を作成` }).click();
  await expect.poll(async () => (await row(request, sid))?.project ?? "").toBe(project);

  await request.post(api(`/api/sessions/${sid}/seen`), { data: {} });
  await page.goto("/#/s");
  const band = page.locator(".bucket.project").filter({ hasText: project });
  await expect(band).toBeVisible();
  await band.getByRole("button", { name: "プロジェクトの設定（作業ディレクトリ・依頼文の注意）" }).click();
  const note = `note for ${project}`;
  await page.locator("#dlg").getByLabel("依頼文の注意").fill(note);
  await page.locator("#dlg").getByRole("button", { name: "注意を保存" }).click();
  await expect.poll(async () => {
    const ps: { name: string; brief?: string }[] = await (await request.get(api("/api/projects"))).json();
    return ps.find((p) => p.name === project)?.brief ?? "";
  }).toBe(note);
});

test("a child started with start_session shows in its parent's children pane", async ({ page, request }) => {
  const kid = uniq("kid task");
  const prompt = `orchestrate\n@mcp start_session {"prompt":"${kid}\\n@say kid done","in_place":"e2e","cwd":"${work}"}`;
  const { sid } = await start(request, prompt);
  await expect.poll(async () => {
    const rows: { parent?: string; title?: string }[] = await (await request.get(api("/api/sessions"))).json();
    return rows.some((r) => r.parent === sid);
  }, { timeout: 30_000 }).toBe(true);
  await page.goto(chatURL(sid));
  await expect(page.getByRole("button", { name: "子セッション" })).toBeVisible();
  const pane = page.locator("#kidspane");
  if (!(await pane.isVisible())) await page.getByRole("button", { name: "子セッション" }).click();
  await expect(pane).toBeVisible();
  await expect(pane).toContainText(kid, { timeout: 20_000 });
});

test("the file pane lists the session's directory and opens a file", async ({ page, request }) => {
  const dir = path.join(work, uniq("files"));
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, "notes.md"), "# Heading from e2e\n\nSome body text.\n");
  const { sid } = await start(request, "files\n@say look at the files", { cwd: dir });
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await barAction(page, "ファイル");
  await page.locator(".fv-lists").getByRole("button", { name: "フォルダ" }).click();
  const entry = page.locator(".fv-row").filter({ hasText: "notes.md" });
  await expect(entry).toBeVisible();
  await entry.click();
  await expect(page.locator("article.doc h1")).toHaveText("Heading from e2e");
});

test("the file pane opens on the session's own files, and paths in a reply open them", async ({ page, request }) => {
  const dir = path.join(work, uniq("project"));
  const made = path.join(dir, "local-llm");
  fs.mkdirSync(path.join(dir, "someone-elses-repo"), { recursive: true });
  const bash = JSON.stringify({ command: `mkdir -p ${made} && cd ${made} && cat > 01-決裁資料.md` });
  const { sid } = await start(request, `files\n@tool Bash ${bash}\n@say 資料は \`01-決裁資料.md\` と \`${made}/\` です。\`nowhere.md\` はありません`, { cwd: dir });
  // A file older than the conversation is not the session's own: write it
  // once the transcript has begun, not as soon as the session has an id.
  await expect.poll(async () => {
    const r = await request.get(api(`/api/sessions/${sid}/transcript?mode=tail`));
    return r.ok() ? ((await r.json()).data ?? "").length : 0;
  }, { timeout: 20_000 }).toBeGreaterThan(0);
  fs.mkdirSync(made, { recursive: true });
  fs.writeFileSync(path.join(made, "01-決裁資料.md"), "# 決裁資料\n");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await barAction(page, "ファイル");
  const own = page.locator(".fv-own .fv-row");
  await expect(own).toHaveCount(1);
  await expect(own).toContainText("01-決裁資料.md");
  await expect(page.locator("#side, dialog.viewer").getByText("someone-elses-repo")).toHaveCount(0);
  await page.locator(".viewer-bar").getByRole("button", { name: "閉じる" }).click();
  const links = page.locator(".file-link");
  await expect(links).toHaveCount(2);
  await links.first().click();
  await expect(page.locator("article.doc h1")).toHaveText("決裁資料");
  await page.locator(".viewer-bar").getByRole("button", { name: "閉じる" }).click();
  await links.nth(1).click();
  await expect(page.locator(".fv-dir")).toHaveText("local-llm");
  await expect(page.locator(".fv-row").filter({ hasText: "01-決裁資料.md" }).last()).toBeVisible();
});

test("each pane keeps its own width: changing one moves no other", async ({ page, request }) => {
  await page.setViewportSize({ width: 1600, height: 900 });
  const { sid } = await start(request, "pane widths\n@say wide");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  const list = page.locator(".split-list"), tasks = page.locator("#taskpane");
  if (!(await tasks.isVisible())) await page.locator("#taskstoggle").click();
  await expect(list).toBeVisible();
  await expect(tasks).toBeVisible();
  const width = async (l: typeof list) => Math.round((await l.boundingBox())!.width);
  const drag = async (name: string, dx: number) => {
    const b = (await page.locator(`.split-handle[data-pane=${name}]`).boundingBox())!;
    const x = b.x + b.width / 2;
    await page.mouse.move(x, 450);
    await page.mouse.down();
    await page.mouse.move(x + dx, 450, { steps: 5 });
    await page.mouse.up();
  };
  const [l0, t0] = [await width(list), await width(tasks)];
  await drag("tasks", -120);
  expect([await width(list), await width(tasks)]).toEqual([l0, t0 + 120]);
  await drag("list", 60);
  expect([await width(list), await width(tasks)]).toEqual([l0 + 60, t0 + 120]);
  // As far as it goes: it stops at the chat's minimum, not in the list.
  await drag("tasks", -1500);
  expect(await width(list)).toBe(l0 + 60);
  await drag("tasks", 200);
  const t1 = await width(tasks);
  await page.reload();
  await expect(tasks).toBeVisible();
  await expect.poll(async () => [await width(list), await width(tasks)]).toEqual([l0 + 60, t1]);
  await page.locator(".split-handle[data-pane=list]").dblclick();
  expect([await width(list), await width(tasks)]).toEqual([l0, t1]);
});

test("the terminal view connects to claude's screen and types into it", async ({ page, request }) => {
  const { sid } = await start(request, "terminal\n@say on the terminal");
  await idle(request, sid);
  await page.goto(chatURL(sid));
  await barAction(page, "ターミナル");
  await expect(page.locator(".xterm")).toBeVisible();
  const box = page.getByPlaceholder("テキストを送信（日本語入力向け・Enter で送信+改行）");
  await box.fill("@say typed through xterm");
  await box.press("Enter");
  await expect(page.locator(".xterm-rows")).toContainText("typed through xterm");
});

test("an outside sender's input shows in its colour under its name", async ({ page, request }) => {
  const { sid } = await start(request, "relay check\n@say which one?\n@mcp set_status {\"status\":\"answer\",\"note\":\"pick A or B\"}");
  await idle(request, sid);
  // The sender talks to the collector itself (/ext is never on the hub).
  const send = () => request.post(`${env("CCDASH_COLLECTOR")}/ext/sessions/${sid}/input`, {
    headers: { Authorization: `Bearer ${env("CCDASH_SENDER_TOKEN")}` },
    data: { text: "B にする\n@say relayed ok", require_wait: ["answer"], ref: uniq("web") },
  });
  // claude takes input a few seconds after it started (messageBoot).
  await expect.poll(async () => (await send()).status(), { timeout: 30_000, intervals: [1000] }).toBe(200);
  await page.goto(chatURL(sid));
  const bubble = page.locator(".bubble.user.ext").filter({ hasText: "B にする" });
  await expect(bubble).toBeVisible({ timeout: 20_000 });
  await expect(bubble.locator(".ext-from")).toHaveText("ポコから");
  expect(await bubble.getAttribute("style")).toContain("#f97316");
  // A prompt the operator typed stays the accent bubble.
  await expect(page.locator(".bubble.user:not(.ext)").filter({ hasText: "relay check" })).toBeVisible();
});

test("a session an outside sender started carries the sender's name in the list and its request in the sender's colour", async ({ page, request }) => {
  // ccdash mcp --sender poco starts it through the collector's /ext/start.
  const r = await request.post(`${env("CCDASH_COLLECTOR")}/ext/start`, {
    headers: { Authorization: `Bearer ${env("CCDASH_SENDER_TOKEN")}` },
    data: { cwd: work, prompt: "poco's job\n@say poco job done" },
  });
  expect(r.ok(), `POST /ext/start: ${r.status()} ${await r.text()}`).toBeTruthy();
  const sid = await sessionOfKey(request, (await r.json()).ptyKey);
  await idle(request, sid);
  expect((await row(request, sid))?.parent).toBe("sender:poco");
  await page.goto("/#/s");
  const chip = page.locator(`.srow[data-sid="${sid}"]`).first().locator(".chip.via.sender");
  await expect(chip).toHaveText("ポコ", { timeout: 20_000 });
  await page.goto(chatURL(sid));
  const bubble = page.locator(".bubble.user.ext").filter({ hasText: "poco's job" });
  await expect(bubble).toBeVisible({ timeout: 20_000 });
  await expect(bubble.locator(".ext-from")).toHaveText("ポコから");
});
