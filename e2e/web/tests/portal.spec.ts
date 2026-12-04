import { test, expect, type APIRequestContext } from "@playwright/test";

// Each test sets up its own session through the hub right before it looks
// at it (the collector holds an approval for 25 s, and the list's order
// moves with NEW), the way the portal itself starts one.
const env = (k: string) => {
  const v = process.env[k];
  if (!v) throw new Error(`${k} is not set: run through internal/e2e TestWebPortal`);
  return v;
};
const dev = env("CCDASH_DEV");
const work = env("CCDASH_WORK");
const api = (p: string) => `/api/d/${dev}${p}`;
const chatURL = (sid: string) => `/#/d/${dev}/s/${sid}`;

type Row = { session_id: string; status: string; project?: string; pending_count?: number; attention?: string };

async function start(request: APIRequestContext, prompt: string, extra: Record<string, unknown> = {}): Promise<{ key: string; sid: string }> {
  const r = await request.post(api("/pty/start"), { data: { cwd: work, prompt, ...extra } });
  expect(r.ok()).toBeTruthy();
  const key: string = (await r.json()).ptyKey;
  let sid = "";
  await expect.poll(async () => {
    const list: { key: string; pid: number }[] = await (await request.get(api("/pty/"))).json();
    const pid = list.find((e) => e.key === key)?.pid;
    sid = list.find((e) => e.pid === pid && !e.key.startsWith("pid-"))?.key ?? "";
    return sid;
  }, { timeout: 20_000 }).not.toBe("");
  return { key, sid };
}

async function row(request: APIRequestContext, sid: string): Promise<Row | undefined> {
  const rows: Row[] = await (await request.get(api("/api/sessions"))).json();
  return rows.find((r) => r.session_id === sid);
}

test("the session list shows a session under its project band", async ({ page, request }) => {
  const { sid } = await start(request, "listed session\n@say listed", { project: "web-e2e" });
  await expect.poll(async () => (await row(request, sid))?.status, { timeout: 20_000 }).toBe("idle");
  // Seen, so it stays in its project block instead of moving up to NEW.
  await request.post(api(`/api/sessions/${sid}/seen`), { data: {} });
  await page.goto("/#/s");
  await expect(page.getByText("listed session").first()).toBeVisible();
  await expect(page.getByText("web-e2e").first()).toBeVisible();
});

test("an approval card in the chat lets the tool run", async ({ page, request }) => {
  const { sid } = await start(request, "needs approval\n@perm Bash {\"command\":\"make deploy\",\"description\":\"本番に出す\"}\n@say deploy finished");
  await page.goto(chatURL(sid));
  const card = page.locator(".approval").first();
  await expect(card).toBeVisible();
  await expect(card).toContainText("make deploy");
  await card.getByRole("button", { name: "許可", exact: true }).click();
  await expect(page.getByText("deploy finished").first()).toBeVisible();
});

test("the decisions page lists what waits on the operator", async ({ page, request }) => {
  await start(request, "waits for an answer\n@say which one?\n@mcp set_status {\"status\":\"answer\",\"note\":\"pick one\"}");
  await page.goto("/#/inbox");
  await expect(page.getByText("waits for an answer").first()).toBeVisible();
});

test("a question on claude's screen is answered from its card", async ({ page, request }) => {
  const { sid } = await start(request, "needs an answer\n@question Which color?|Red|Blue\n@say got the answer");
  await page.goto(chatURL(sid));
  const card = page.locator(".ask").filter({ hasText: "Which color?" }).first();
  await expect(card).toBeVisible();
  await card.getByRole("button", { name: /Blue/ }).click();
  await expect(page.getByText("got the answer").first()).toBeVisible();
});

test("text sent from the chat composer reaches claude", async ({ page, request }) => {
  const { sid } = await start(request, "plain chat\n@say hello from claude");
  await page.goto(chatURL(sid));
  await expect(page.getByText("hello from claude").first()).toBeVisible();
  const box = page.getByPlaceholder("メッセージ");
  await box.fill("from the browser\n@say typed from the browser");
  await box.press("Enter");
  await expect(page.getByText("typed from the browser").last()).toBeVisible();
});
