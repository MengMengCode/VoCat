import { expect, test } from "@playwright/test";

test.use({ baseURL: "https://127.0.0.1:17475" });

test("cannot enable OTP cleanup until the saved retention settings have been read", async ({ page, request }) => {
  const reset = await request.post("/__e2e/reset", { headers: { "X-VoCat-E2E": "fixture" } });
  expect(reset.status()).toBe(204);
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  const writes: unknown[] = [];
  const saved = { auto_clear_modem_storage: true, auto_delete_otp_enabled: false, auto_delete_otp_ttl_minutes: 17 };
  let readState: "failed" | "incomplete" | "ready" = "failed";
  let finishRead!: () => void;
  const pendingRead = new Promise<void>(resolve => { finishRead = resolve; });
  await page.route("**/api/settings/sms", async route => {
    if (route.request().method() === "PUT") {
      const body = route.request().postDataJSON();
      writes.push(body);
      Object.assign(saved, body);
    } else if (readState === "failed") {
      return route.fulfill({ status: 503, json: { error: { message: "Settings unavailable" } } });
    } else if (readState === "incomplete") {
      await pendingRead;
      return route.fulfill({ json: { data: { auto_clear_modem_storage: true } } });
    }
    await route.fulfill({ json: { data: saved } });
  });

  await page.goto("/login?redirect=%2Fsettings");
  await page.locator('input[autocomplete="username"]').fill("admin");
  await page.locator('input[autocomplete="current-password"]').fill("browser-test-local-password");
  await page.getByRole("button", { name: "Sign In", exact: true }).click();
  const card = page.locator(".ui-card").filter({ has: page.getByRole("heading", { name: "Auto-delete one-time verification codes" }) });
  const toggle = card.getByRole("switch");
  await expect(page.getByText("Failed to load SMS storage settings", { exact: true }).first()).toBeVisible();
  // A native click exercises the control even when Playwright would wait for it to become enabled.
  await toggle.evaluate((button: HTMLButtonElement) => button.click());
  await expect(toggle).toBeDisabled();
  await expect(card.getByRole("button", { name: "Unknown", exact: true })).toBeDisabled();
  expect(writes).toEqual([]);

  readState = "incomplete";
  const retry = card.getByRole("button", { name: "Retry", exact: true });
  await retry.click();
  await expect(card.getByRole("button", { name: "Loading…", exact: true })).toBeDisabled();
  await expect(toggle).toBeDisabled();
  finishRead();
  await expect(retry).toBeEnabled();
  await expect(toggle).toBeDisabled();
  readState = "ready";
  await retry.click();
  await expect(card.getByRole("button", { name: "17 min", exact: true })).toBeEnabled();
  await expect(toggle).not.toBeChecked();
  await toggle.click();
  await expect(toggle).toBeChecked();
  expect(writes).toEqual([{ auto_delete_otp_enabled: true }]);
});
