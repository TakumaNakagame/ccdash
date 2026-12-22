import { expect, type APIRequestContext, type Page } from "@playwright/test";

// Shared by the specs. Each test sets up its own session through the hub
// right before it looks at it (the collector holds an approval for 25 s,
// and the list's order moves with NEW), the way the portal itself starts
// one.
export const env = (k: string) => {
  const v = process.env[k];
  if (!v) throw new Error(`${k} is not set: run through internal/e2e TestWebPortal`);
  return v;
};
export const dev = env("CCDASH_DEV");
export const work = env("CCDASH_WORK");
export const api = (p: string, d = dev) => `/api/d/${d}${p}`;
export const chatURL = (sid: string) => `/#/d/${dev}/s/${sid}`;
// uniq makes names that can't collide with another spec's (they share one
// collector).
export const uniq = (p: string) => `${p}-${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`;

export type Row = {
  session_id: string; status: string; project?: string; pending_count?: number; attention?: string;
  unseen?: boolean; favorite?: boolean; later?: boolean; gen_title?: string; model?: string; parent?: string; title?: string;
};

// sessionOfKey waits for the PTY's session-id alias in GET /pty.
export async function sessionOfKey(request: APIRequestContext, key: string): Promise<string> {
  let sid = "";
  await expect.poll(async () => {
    const r = await request.get(api("/pty/"));
    if (!r.ok()) return ""; // the collector's rate limit: ask again
    const list: { key: string; pid: number }[] = await r.json();
    const pid = list.find((e) => e.key === key)?.pid;
    sid = list.find((e) => e.pid === pid && !e.key.startsWith("pid-"))?.key ?? "";
    return sid;
  }, { timeout: 20_000 }).not.toBe("");
  return sid;
}

export async function start(request: APIRequestContext, prompt: string, extra: Record<string, unknown> = {}): Promise<{ key: string; sid: string }> {
  const post = () => request.post(api("/pty/start"), { data: { cwd: work, prompt, ...extra } });
  let r = await post();
  // The specs share one collector and its rate limit; a 429 started nothing.
  for (let i = 0; i < 10 && r.status() === 429; i++) {
    await new Promise((done) => setTimeout(done, 500));
    r = await post();
  }
  expect(r.ok(), `POST /pty/start: ${r.status()} ${await r.text()}`).toBeTruthy();
  const key: string = (await r.json()).ptyKey;
  return { key, sid: await sessionOfKey(request, key) };
}

export async function row(request: APIRequestContext, sid: string): Promise<Row | undefined> {
  // The specs share one collector, whose rate limit many of them at once can
  // reach: no answer this time, the caller polls.
  const r = await request.get(api("/api/sessions"));
  if (r.status() === 429) return undefined;
  const rows: Row[] = await r.json();
  return rows.find((r) => r.session_id === sid);
}

// idle waits until the session's turn is over.
export async function idle(request: APIRequestContext, sid: string) {
  await expect.poll(async () => (await row(request, sid))?.status, { timeout: 20_000 }).toBe("idle");
}

// menu opens the chat's session menu (the settings button on its bar).
export async function menu(page: Page) {
  await page.getByRole("button", { name: "セッションの詳細と設定" }).click();
  return page.locator("#dlg");
}

// barAction presses one of the chat bar's buttons (ファイル, 差分, ターミナル
// …): on the bar when the chat is wide enough, else from the session menu,
// which lists what the bar hides.
export async function barAction(page: Page, name: string) {
  const onBar = page.locator(".chat-head").locator("a, button").filter({ hasText: name });
  // The buttons show once the session has loaded; a narrow chat keeps them off the bar.
  if (await onBar.first().waitFor({ state: "visible", timeout: 5_000 }).then(() => true, () => false)) return onBar.first().click();
  await (await menu(page)).locator(".menu-acts").getByRole("button", { name }).click();
}
