import { test, expect } from "@playwright/test";

const env = (k: string) => {
  const v = process.env[k];
  if (!v) throw new Error(`${k} is not set: run through internal/e2e TestWebPortal`);
  return v;
};
const dev = env("CCDASH_DEV");
const chatURL = (sid: string) => `/#/d/${dev}/s/${sid}`;

test("the session list shows the sessions and their project", async ({ page }) => {
  await page.goto("/#/s");
  await expect(page.getByText("plain chat").first()).toBeVisible();
  await expect(page.getByText("needs approval").first()).toBeVisible();
  await expect(page.getByText("web-e2e").first()).toBeVisible();
});

test("the decisions page lists what waits on the operator", async ({ page }) => {
  await page.goto("/#/inbox");
  await expect(page.getByText("needs approval").first()).toBeVisible();
  await expect(page.getByText("needs an answer").first()).toBeVisible();
});

test("an approval card in the chat lets the tool run", async ({ page }) => {
  await page.goto(chatURL(env("CCDASH_S_APPROVE")));
  const card = page.locator(".approval").first();
  await expect(card).toBeVisible();
  await expect(card).toContainText("make deploy");
  await card.getByRole("button", { name: "許可", exact: true }).click();
  await expect(page.getByText("deploy finished").first()).toBeVisible();
});

test("a question on claude's screen is answered from its card", async ({ page }) => {
  await page.goto(chatURL(env("CCDASH_S_ASK")));
  const card = page.locator(".ask").filter({ hasText: "Which color?" }).first();
  await expect(card).toBeVisible();
  await card.getByRole("button", { name: /Blue/ }).click();
  await expect(page.getByText("got the answer").first()).toBeVisible();
});

test("text sent from the chat composer reaches claude", async ({ page }) => {
  await page.goto(chatURL(env("CCDASH_S_CHAT")));
  await expect(page.getByText("hello from claude").first()).toBeVisible();
  const box = page.getByPlaceholder("メッセージ");
  await box.fill("from the browser\n@say typed from the browser");
  await box.press("Enter");
  await expect(page.getByText("typed from the browser").last()).toBeVisible();
});
