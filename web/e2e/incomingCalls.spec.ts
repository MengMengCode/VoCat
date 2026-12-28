import { expect, test, type Page } from "@playwright/test";

test.use({ baseURL: "https://127.0.0.1:17475", viewport: { width: 1536, height: 960 } });

function callList(page: Page) {
  return page.getByRole("region", { name: "Incoming Calls", exact: true });
}

function callRow(page: Page, caller: string) {
  return callList(page).getByRole("listitem").filter({ has: page.getByText(caller, { exact: true }) });
}

function callDetails(page: Page) {
  return page.getByRole("region", { name: "Call details", exact: true });
}

async function signIn(page: Page, destination: string) {
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  await page.goto(`/login?redirect=${encodeURIComponent(destination)}`);
  await page.locator('input[autocomplete="username"]').fill("admin");
  await page.locator('input[autocomplete="current-password"]').fill("browser-test-local-password");
  await page.getByRole("button", { name: "Sign In", exact: true }).click();
}

function silentWave(seconds = 0.1) {
  const bytes = Buffer.alloc(44 + 16000 * seconds);
  bytes.write("RIFF");
  bytes.writeUInt32LE(bytes.length - 8, 4);
  bytes.write("WAVEfmt ", 8);
  bytes.writeUInt32LE(16, 16);
  bytes.writeUInt16LE(1, 20);
  bytes.writeUInt16LE(1, 22);
  bytes.writeUInt32LE(8000, 24);
  bytes.writeUInt32LE(16000, 28);
  bytes.writeUInt16LE(2, 32);
  bytes.writeUInt16LE(16, 34);
  bytes.write("data", 36);
  bytes.writeUInt32LE(bytes.length - 44, 40);
  return bytes;
}

test.beforeEach(async ({ request }) => {
  const reset = await request.post("/__e2e/reset", { headers: { "X-VoCat-E2E": "fixture" } });
  expect(reset.status()).toBe(204);
});

test("changes a SIM's incoming call policy independently of its radio settings", async ({ page }) => {
  const iccid = "8901234567890123456";
  const device = { id: "dev1", name: "Test modem", running: true, healthy: true, modem: { iccid } };
  await page.route("**/api/devices", (route) => route.fulfill({ json: { data: { devices: [device] } } }));
  await page.route("**/api/devices/dev1/overview", (route) => route.fulfill({ json: { data: { devices: [device] } } }));

  await signIn(page, "/devices?device=dev1&tab=card");
  const policy = page.getByRole("combobox", { name: "Incoming Call Policy" });
  await expect(policy).toHaveValue("ignore");
  await policy.selectOption("record");
  const saveResponse = page.waitForResponse((response) =>
    response.url().endsWith(`/cards/${iccid}/incoming-call-policy`) && response.request().method() === "PUT",
  );
  await policy.locator("..").getByRole("button", { name: "Save", exact: true }).click();
  const saved = await saveResponse;
  expect(saved.status()).toBe(200);
  expect(saved.request().postDataJSON()).toEqual({ incoming_call_action: "record" });
  await page.reload();
  await expect(policy).toHaveValue("record");
});

test("preserves the modem downlink input on unrelated edits and allows clearing it", async ({ page }) => {
  const legacyInput = "plughw:CARD=Modem,DEV=0";
  // Config must remain editable before the modem has read a SIM or its card policy.
  const device = { id: "dev1", name: "Modem", device_type: "dji_4g", device_backend: "at", modem: {} };
  let config = { ...device, audio_device: legacyInput };
  await page.route("**/api/devices", (route) => route.fulfill({ json: { data: { devices: [device] } } }));
  await page.route("**/api/devices/dev1/overview", (route) => route.fulfill({ json: { data: { devices: [device] } } }));
  await page.route("**/api/devices/dev1/config", (route) => route.fulfill({ json: { data: { config } } }));
  await page.route("**/api/devices/dev1", (route) => {
    config = route.request().postDataJSON().config;
    return route.fulfill({ json: { data: {} } });
  });

  await signIn(page, "/devices?device=dev1&tab=config");
  const input = page.getByLabel("Cellular call downlink audio input (optional)");
  const save = page.getByRole("button", { name: "Save Config", exact: true });
  await expect(input).toHaveValue(legacyInput);
  await page.getByPlaceholder("Display name", { exact: true }).fill("Renamed");
  await save.click();
  await expect.poll(() => config.name).toEqual("Renamed");
  await expect(save).toBeEnabled();
  expect(config.audio_device).toEqual(legacyInput);

  for (const value of ["default", "hw:0", "plughw:CARD=dev,0", "hw:2,0;cmd", "hw:Modem,1000"]) {
    await input.fill(value);
    await expect(input).toHaveAttribute("aria-invalid", "true");
    await expect(save).toBeDisabled();
  }
  for (const value of ["hw:2,0", "plughw:My_Modem-2,0", "hw:CARD=Modem,DEV=1", ""]) {
    await input.fill(value);
    await expect(save).toBeEnabled();
  }
  await save.click();
  await expect.poll(() => config.audio_device).toBe("");
});

test("adds a 410 with its own audio input and hides it for a SIM reader", async ({ page }) => {
  const devices = [
    { discovery_key: "a", driver_name: "Modem A", mode: "at", device_type: "pcie_ec20_ec25" },
    { discovery_key: "b", driver_name: "Modem B", mode: "qmi", device_type: "wifi_410", control_path: "/dev/cdc-wdm1" },
    { discovery_key: "r", reader_name: "SIM Reader", hardware_kind: "pcsc", mode: "pcsc", vendor_id: 0, product_id: 0 },
  ];
  const writes: unknown[] = [];
  await page.route("**/api/devices", (route) => {
    if (route.request().method() === "POST") writes.push(route.request().postDataJSON().config);
    return route.fulfill({ json: { data: { devices: [] } } });
  });
  await page.route("**/api/devices/discovered?*", (route) => route.fulfill({ json: { data: { devices } } }));

  await signIn(page, "/devices");
  await page.getByRole("button", { name: "Add Device", exact: true }).click();
  const modal = page.getByRole("dialog");
  const input = modal.getByLabel("Cellular call downlink audio input (optional)");
  const save = modal.getByRole("button", { name: "Save", exact: true });
  await modal.getByText("Modem A", { exact: true }).click();
  await expect(input).toHaveValue("");
  await input.fill("hw:2,0");
  await modal.getByText("Modem B", { exact: true }).click();
  await expect(input).toHaveValue("");
  await modal.getByText("SIM Reader", { exact: true }).click();
  await expect(input).toHaveCount(0);
  await modal.getByText("Modem B", { exact: true }).click();
  await modal.getByPlaceholder("e.g. ec20_3").fill("modem_b");
  await input.fill("pulse");
  await expect(save).toBeDisabled();
  await input.fill(" plughw:Modem_B,0 ");
  await save.click();
  await expect(modal).toBeHidden();
  expect(writes).toEqual([expect.objectContaining({ id: "modem_b", device_type: "wifi_410", audio_device: "plughw:Modem_B,0" })]);
});

test("protects retention settings on a partial read and keeps the token private", async ({ page }) => {
  const account = "1234567890abcdef1234567890abcdef";
  const token = "fixture_cloudflare_token";
  let data = {
    audio_retention_days: 0, history_retention_days: 0, delete_after_transcription: false,
    transcription_enabled: false, cloudflare_account_id: "", has_cloudflare_token: false,
  };
  let partial = true;
  const writes: unknown[] = [];
  await page.route("**/api/calls/settings", (route) => {
    if (route.request().method() === "PUT") {
      const { cloudflare_token, ...update } = route.request().postDataJSON();
      writes.push(route.request().postDataJSON());
      data = { ...update, has_cloudflare_token: !!cloudflare_token || (!!update.cloudflare_account_id && data.has_cloudflare_token) };
    }
    return route.fulfill({ json: { data: partial ? { audio_retention_days: 42 } : data } });
  });

  await signIn(page, "/calls");
  const settings = page.getByRole("button", { name: "Voice settings" });
  const modal = page.getByRole("dialog");
  const save = modal.getByRole("button", { name: "Save", exact: true });
  const audioDays = modal.getByRole("spinbutton", { name: "Recording retention (days)" });
  const historyDays = modal.getByRole("spinbutton", { name: "Call history retention (days)" });
  const enabled = modal.getByRole("switch", { name: "Online transcription" });
  const accountInput = modal.getByLabel("Cloudflare account ID", { exact: true });
  const tokenInput = modal.getByLabel("Cloudflare API token", { exact: true });
  await settings.click();
  await expect(modal.getByRole("alert")).toContainText("Failed to load voice settings");
  await expect(save).toBeDisabled();
  partial = false;
  await modal.getByRole("button", { name: "Retry" }).click();
  await expect(audioDays).toHaveValue("0");
  await expect(historyDays).toHaveValue("0");
  await expect(enabled).not.toBeChecked();
  await expect(modal).toContainText("permanently deleted");
  await audioDays.fill("3651");
  await expect(save).toBeDisabled();
  await audioDays.fill("30");
  await historyDays.fill("1.5");
  await expect(save).toBeDisabled();
  await historyDays.fill("3650");
  await enabled.click();
  await expect(modal).toContainText("Cloudflare Workers AI");
  await expect(modal).toContainText("Whisper large-v3-turbo");
  await expect(modal).toContainText("Caller numbers are not included");
  await accountInput.fill(account);
  await expect(save).toBeDisabled();
  await tokenInput.fill(token);
  await expect(tokenInput).toHaveAttribute("type", "password");
  await modal.getByRole("switch", { name: "Automatically delete recordings after transcription" }).click();
  await save.click();
  await expect(modal).toBeHidden();
  const update = {
    audio_retention_days: 30, history_retention_days: 3650, delete_after_transcription: true,
    transcription_enabled: true, cloudflare_account_id: account,
  };
  expect(writes).toEqual([{ ...update, cloudflare_token: token }]);

  await settings.click();
  await expect(enabled).toBeChecked();
  await expect(tokenInput).toHaveValue("");
  await expect(modal).toContainText("Leave blank to keep the saved token.");
  await accountInput.fill("a".repeat(32));
  await expect(save).toBeDisabled();
  await accountInput.fill(account);
  await audioDays.fill("0");
  await expect(modal).toContainText("Recordings will be deleted earlier");
  await save.click();
  await expect(modal).toBeHidden();
  expect(writes[1]).toEqual({ ...update, audio_retention_days: 0 });

  await settings.click();
  await enabled.click();
  const clear = modal.getByRole("switch", { name: "Also remove the saved account and token" });
  await expect(clear).not.toBeChecked();
  await clear.click();
  await save.click();
  await expect(modal).toBeHidden();
  expect(writes[2]).toEqual({
    ...update, audio_retention_days: 0, transcription_enabled: false, cloudflare_account_id: "",
  });
});

test("polls a transcript without interrupting playback and removes deleted recordings", async ({ page }) => {
  await page.clock.install();
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText: async (text: string) => { document.body.dataset.copied = text; } },
    });
  });
  const shared = {
    device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "vowifi",
    action: "record", status: "recorded", has_audio: true, audio_format: "wav",
  };
  let phase = "pending";
  const transcript = "Test message.\nPlease call the office.";
  await page.route("**/api/calls?*", (route) => route.fulfill({
    json: { items: [
      { ...shared, id: 2, caller: "Saved caller", transcription_status: phase, has_audio: phase !== "completed",
        transcript: phase === "completed" ? transcript : undefined },
      { ...shared, id: 1, caller: "Failed caller", transcription_status: "failed" },
    ] },
  }));
  await page.route("**/api/calls/2/audio", (route) => route.fulfill({ contentType: "audio/wav", body: silentWave(30) }));

  await signIn(page, "/calls");
  const details = callDetails(page);
  const download = details.getByRole("link", { name: "Download recording" });
  await expect(details.getByText("Waiting for transcription")).toBeVisible();
  await details.getByRole("button", { name: "Play recording" }).click();
  await expect(details.locator("audio")).toHaveJSProperty("paused", false);
  const player = await details.locator("audio").elementHandle();
  phase = "processing";
  await page.clock.fastForward(5500);
  await expect(details.getByText("Transcribing…")).toBeVisible();
  expect(await player.evaluate((el: HTMLAudioElement) => el.isConnected && !el.paused)).toBe(true);

  phase = "completed";
  await page.clock.fastForward(5500);
  await expect(details.getByText("Test message.", { exact: false })).toBeVisible();
  await expect(callRow(page, "Saved caller").getByText("Recording deleted")).toBeVisible();
  await expect(download).toHaveCount(0);
  await expect(details.locator("audio")).toHaveCount(0);
  await expect.poll(() => player.evaluate((el: HTMLAudioElement) => el.paused)).toBe(true);
  await details.getByRole("button", { name: "Copy transcript" }).click();
  await expect(page.locator("body")).toHaveAttribute("data-copied", transcript);

  await callRow(page, "Failed caller").getByRole("button").click();
  await expect(details.getByText(/Transcription failed/)).toBeVisible();
  await expect(download).toHaveAttribute("download", "call-1.wav");
  await expect(details.getByRole("button", { name: "Copy transcript" })).toHaveCount(0);
});

async function mockCallDeletion(page: Page, fail = false) {
  const shared = { device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "cellular", action: "record" };
  const history = [
    { ...shared, id: 3, caller: "Saved caller", status: "recorded", has_audio: true, audio_format: "wav",
      transcription_status: "completed", transcript: "Keep this message." },
    { ...shared, id: 2, caller: "Live caller", status: "recording", has_audio: false },
    { ...shared, id: 1, caller: "Older caller", status: "recorded", has_audio: true, audio_format: "wav" },
  ];
  const deletes: string[] = [];
  await page.route("**/api/calls?*", (route) => {
    const recorded = new URL(route.request().url()).searchParams.get("filter") === "recorded";
    return route.fulfill({ json: { items: history.filter((call) => !recorded || call.has_audio) } });
  });
  await page.route(/\/api\/calls\/\d+(?:\/audio)?$/, (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    const audio = path.endsWith("/audio");
    const index = history.findIndex((call) => call.id === Number(path.split("/")[3]));
    if (request.method() === "DELETE") deletes.push(path);
    if (index < 0 || (audio && !history[index].has_audio)) return route.fulfill({ status: 404 });
    if (request.method() === "GET" && audio) return route.fulfill({ contentType: "audio/wav", body: silentWave(30) });
    if (request.method() !== "DELETE") return route.fulfill({ status: 405 });
    if (fail) return route.fulfill({ status: 500, json: { error: { message: "Delete failed" } } });
    if (audio) history[index] = { ...history[index], has_audio: false, audio_format: "" };
    else history.splice(index, 1);
    return route.fulfill({ json: { data: { deleted: true } } });
  });
  return deletes;
}

async function confirmCallDeletion(page: Page, action: "Delete recording" | "Delete call record", choice: "Cancel" | "Delete") {
  await callDetails(page).getByRole("button", { name: action, exact: true }).click();
  const dialog = page.getByRole("alertdialog");
  await dialog.getByRole("button", { name: choice, exact: true }).click();
  await expect(dialog).toBeHidden();
}

test("canceling either deletion sends no request, then deleting only audio stops playback and keeps the transcript", async ({ page }) => {
  const deletes = await mockCallDeletion(page);
  await signIn(page, "/calls");
  const details = callDetails(page);
  const download = details.getByRole("link", { name: "Download recording" });
  const transcript = details.getByText("Keep this message.", { exact: true });
  await expect(transcript).toBeVisible();
  await confirmCallDeletion(page, "Delete call record", "Cancel");
  await confirmCallDeletion(page, "Delete recording", "Cancel");
  expect(deletes).toEqual([]);
  await expect(download).toHaveAttribute("download", "call-3.wav");
  await details.getByRole("button", { name: "Play recording", exact: true }).click();
  const audio = details.locator("audio");
  await expect(audio).toHaveJSProperty("paused", false);
  const player = await audio.elementHandle();

  await confirmCallDeletion(page, "Delete recording", "Delete");
  await expect(page.getByRole("status").getByText("Recording deleted", { exact: true })).toBeVisible();
  await expect(callRow(page, "Saved caller").getByText("Recording deleted", { exact: true })).toBeVisible();
  expect(deletes).toEqual(["/api/calls/3/audio"]);
  await expect(callList(page).getByRole("listitem")).toHaveCount(3);
  await expect(transcript).toBeVisible();
  await expect(details.getByRole("button", { name: "Copy transcript" })).toBeVisible();
  await expect(download).toHaveCount(0);
  await expect(audio).toHaveCount(0);
  await expect.poll(() => player.evaluate((el: HTMLAudioElement) => el.paused)).toBe(true);

  await confirmCallDeletion(page, "Delete call record", "Delete");
  await expect(page.getByRole("status").getByText("Call record deleted", { exact: true })).toBeVisible();
  await expect(callList(page).getByRole("listitem")).toHaveCount(2);
  expect(deletes).toEqual(["/api/calls/3/audio", "/api/calls/3"]);
  await expect(callRow(page, "Saved caller")).toHaveCount(0);
  await expect(transcript).toHaveCount(0);
  await expect(details.getByRole("heading", { name: "Live caller" })).toBeVisible();
});

test("deleting audio while switching to With recordings updates the current filter", async ({ page }) => {
  await mockCallDeletion(page);
  let finishDelete!: () => void;
  const pending = new Promise<void>((resolve) => { finishDelete = resolve; });
  await page.route("**/api/calls/3/audio", async (route) => {
    if (route.request().method() === "DELETE") await pending;
    await route.fallback();
  });
  await signIn(page, "/calls");
  const rows = callList(page).getByRole("listitem");
  const recorded = page.getByRole("button", { name: "With recordings", exact: true });
  const deleting = page.waitForRequest((request) => request.method() === "DELETE" && request.url().endsWith("/calls/3/audio"));
  try {
    await confirmCallDeletion(page, "Delete recording", "Delete");
    await deleting;
    await recorded.click();
    await expect(rows).toHaveCount(2);
    await expect(callRow(page, "Saved caller")).toBeVisible();
    // Prevent the periodic refresh from hiding a stale deletion result.
    await page.evaluate(() => {
      Object.defineProperty(document, "hidden", { configurable: true, value: true });
      document.dispatchEvent(new Event("visibilitychange"));
    });
  } finally {
    finishDelete();
  }
  await expect(page.getByRole("status").getByText("Recording deleted", { exact: true })).toBeVisible();
  await expect(recorded).toHaveAttribute("aria-pressed", "true");
  await expect(rows).toHaveCount(1);
  await expect(callRow(page, "Older caller")).toBeVisible();
  await expect(callDetails(page).getByRole("link", { name: "Download recording" })).toHaveAttribute("download", "call-1.wav");
});

test("keeps both delete actions unavailable while a call is recording", async ({ page }) => {
  const deletes = await mockCallDeletion(page);
  await signIn(page, "/calls");
  await callRow(page, "Live caller").getByRole("button").click();
  const details = callDetails(page);
  await expect(details.getByText("Recording", { exact: true })).toBeVisible();
  await expect(details.getByRole("button", { name: /^Delete (recording|call record)$/ })).toHaveCount(0);
  expect(deletes).toEqual([]);
});

test("mobile deletion returns to the filtered list and removes only the chosen record", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const deletes = await mockCallDeletion(page);
  await signIn(page, "/calls");
  const list = callList(page);
  const filter = list.getByRole("button", { name: "With recordings", exact: true });
  await filter.click();
  await expect(list.getByRole("listitem")).toHaveCount(2);
  await callRow(page, "Older caller").getByRole("button").click();
  await expect(callDetails(page).getByRole("link", { name: "Download recording" })).toHaveAttribute("download", "call-1.wav");
  await confirmCallDeletion(page, "Delete call record", "Delete");
  await expect(callDetails(page)).toBeHidden();
  await expect(filter).toHaveAttribute("aria-pressed", "true");
  await expect(list.getByRole("listitem")).toHaveCount(1);
  await expect(callRow(page, "Older caller")).toHaveCount(0);
  await expect(callRow(page, "Saved caller")).toBeVisible();
  expect(deletes).toEqual(["/api/calls/1"]);
});

for (const action of ["Delete recording", "Delete call record"] as const) {
  test(`keeps the selected call, audio and transcript after a failed "${action}" request`, async ({ page }) => {
    const deletes = await mockCallDeletion(page, true);
    await signIn(page, "/calls");
    const details = callDetails(page);
    await confirmCallDeletion(page, action, "Delete");
    const error = action === "Delete recording" ? "Failed to delete recording" : "Failed to delete call record";
    await expect(page.getByRole("status").getByText(error)).toBeVisible();
    expect(deletes).toEqual([action === "Delete recording" ? "/api/calls/3/audio" : "/api/calls/3"]);
    await expect(callList(page).getByRole("listitem")).toHaveCount(3);
    await expect(callRow(page, "Saved caller").getByText("Recorded", { exact: true })).toBeVisible();
    await expect(details.getByText("Keep this message.", { exact: true })).toBeVisible();
    await expect(details.getByRole("link", { name: "Download recording" })).toHaveAttribute("download", "call-3.wav");
    await expect(details.getByRole("button", { name: action, exact: true })).toBeEnabled();
  });
}

test("reconciles expired and cleared calls beyond the first filtered page", async ({ page }) => {
  const history = Array.from({ length: 52 }, (_, index) => ({
    id: 52 - index, caller: "History " + (52 - index), device_id: "dev1", received_at: "2026-12-15T02:13:00Z",
    environment: "vowifi", action: "record", status: "recorded", has_audio: true, audio_format: "wav",
  }));
  let pruned = false;
  await page.route("**/api/calls?*", (route) => {
    const params = new URL(route.request().url()).searchParams;
    const cursor = Number(params.get("before_id") ?? Infinity);
    const recorded = params.get("filter") === "recorded";
    const items = history.filter((call) => call.id < cursor && (!pruned || call.id > (recorded ? 2 : 1)));
    return route.fulfill({ json: { items: items.slice(0, Number(params.get("limit"))) } });
  });
  await signIn(page, "/calls");
  const rows = callList(page).getByRole("listitem");
  const download = callDetails(page).getByRole("link", { name: "Download recording" });
  await page.getByRole("button", { name: "With recordings", exact: true }).click();
  await expect(rows).toHaveCount(50);
  await page.getByRole("button", { name: "Load More" }).click();
  await expect(rows).toHaveCount(52);
  await callRow(page, "History 2").getByRole("button").click();
  await expect(download).toHaveAttribute("download", "call-2.wav");
  pruned = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(rows).toHaveCount(50);
  await expect(callRow(page, "History 1")).toHaveCount(0);
  await expect(callRow(page, "History 2")).toHaveCount(0);
  await expect(download).toHaveAttribute("download", "call-52.wav");
  await expect(page.getByRole("button", { name: "Load More" })).toHaveCount(0);
});

test("plays WAV and offers the original when the browser cannot play AMR-WB", async ({ page }) => {
  await page.addInitScript(() => {
    const canPlayType = HTMLMediaElement.prototype.canPlayType;
    HTMLMediaElement.prototype.canPlayType = function (type) {
      return type === "audio/amr-wb" ? "" : canPlayType.call(this, type);
    };
  });
  const shared = {
    device_id: "dev1", iccid: "8901234567890123456", received_at: "2026-12-15T02:13:00Z",
    environment: "vowifi", action: "record", status: "recorded", has_audio: true,
  };
  await page.route("**/api/extensions", (route) => route.fulfill({
    json: { data: [{ id: "test-plugin", enabled: true, contributions: [
      { id: "sidebar", label: "Test Plugin", location: "sidebar", after: "sms" },
    ] }] },
  }));
  await page.route("**/api/calls?*", (route) => route.fulfill({
    json: { items: [
      { ...shared, id: 7, caller: "+12025550101", audio_format: "wav", duration_ms: 10000 },
      { ...shared, id: 6, caller: "+12025550102", audio_format: "awb" },
      { ...shared, id: 5, caller: "+12025550103", has_audio: false, status: "unsupported" },
      { ...shared, id: 4, caller: "+12025550104", has_audio: false, status: "canceled" },
    ] },
  }));
  let mediaRequests = 0;
  await page.route("**/api/calls/7/audio", (route) => {
    mediaRequests++;
    // As with http.ServeContent, acknowledge the browser's byte ranges so
    // that the waveform is seekable while playback is paused.
    const wav = silentWave(10);
    const range = /^bytes=(\d+)-(\d*)$/.exec(route.request().headers().range || "");
    const first = range ? Number(range[1]) : 0;
    const last = range?.[2] ? Math.min(Number(range[2]), wav.length - 1) : wav.length - 1;
    return route.fulfill({
      status: range ? 206 : 200,
      contentType: "audio/wav",
      headers: { "Content-Length": String(last - first + 1), "Accept-Ranges": "bytes",
        ...(range ? { "Content-Range": `bytes ${first}-${last}/${wav.length}` } : {}) },
      body: wav.subarray(first, last + 1),
    });
  });
  await signIn(page, "/calls");
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  await expect(nav.getByRole("link", { name: "Test Plugin" })).toBeVisible();
  await expect(nav.locator('a[href="/sms"] + a[href="/calls"]')).toHaveText("Voice Test");
  await expect(page.getByRole("heading", { name: "Voice Test" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Incoming Calls" })).toBeVisible();
  await expect(page.getByRole("button", { name: /dial|place call|test call|outbound/i })).toHaveCount(0);
  const wav = callRow(page, "+12025550101");
  const amr = callRow(page, "+12025550102");
  const unsupported = callRow(page, "+12025550103");
  const canceled = callRow(page, "+12025550104");
  const details = callDetails(page);
  const download = details.getByRole("link", { name: "Download recording" });
  const audio = details.locator('audio[aria-label="Call recording"]');
  const play = details.getByRole("button", { name: "Play recording", exact: true });
  await expect(wav.getByText("Recorded", { exact: true })).toBeVisible();
  await expect(callList(page).locator("audio")).toHaveCount(0);
  // Desktop selects the newest call without fetching private audio.
  await expect(download).toHaveAttribute("download", "call-7.wav");
  await expect(audio).toHaveAttribute("src", "/api/calls/7/audio");
  await expect(audio).toHaveAttribute("preload", "none");
  await expect(wav.getByText(/00:10/)).toBeVisible();
  await expect(details.getByText("00:10")).toBeVisible();
  await expect(play).toBeVisible();
  expect(mediaRequests).toBe(0);

  const mediaRequest = page.waitForRequest("**/api/calls/7/audio");
  await play.click();
  expect((await (await mediaRequest).allHeaders()).cookie).toContain("vocat_session=");
  await expect.poll(() => audio.evaluate((node: HTMLAudioElement) => node.duration)).toBeGreaterThan(0);
  await expect(audio).toHaveJSProperty("paused", false);
  await details.getByRole("button", { name: "Pause recording", exact: true }).click();
  await expect(audio).toHaveJSProperty("paused", true);
  await expect(play).toBeVisible();
  await details.getByRole("button", { name: "Mute", exact: true }).click();
  await expect(audio).toHaveJSProperty("muted", true);
  await details.getByRole("button", { name: /Playback speed/ }).click();
  await expect(audio).toHaveJSProperty("playbackRate", 1.25);
  await details.getByRole("slider", { name: "Recording position" }).press("End");
  await expect.poll(() => audio.evaluate((el: HTMLAudioElement) => el.currentTime)).toBeGreaterThan(9);
  await details.getByRole("slider", { name: "Recording position" }).press("Home");
  await play.click();
  const oldPlayer = await audio.elementHandle();
  await expect(audio).toHaveJSProperty("paused", false);

  await amr.getByRole("button").click();
  await expect.poll(() => oldPlayer!.evaluate((el: HTMLAudioElement) => el.paused)).toBe(true);
  await expect(download).toHaveAttribute("download", "call-6.awb");
  await expect(play).toHaveCount(0);
  await expect(details.locator("audio")).toHaveCount(0);
  await expect(details.getByText("AMR-WB", { exact: true })).toBeVisible();
  await expect(details.getByText("This recording format cannot play in this browser. Download the original file.")).toBeVisible();
  await expect(unsupported.getByText("Action unsupported", { exact: true })).toBeVisible();
  await unsupported.getByRole("button").click();
  await expect(download).toHaveCount(0);
  await expect(canceled.getByText("Canceled by caller", { exact: true })).toBeVisible();
});

test("opens supported AMR and AMR-WB in the native player and keeps download links", async ({ page }) => {
  await page.addInitScript(() => {
    const canPlayType = HTMLMediaElement.prototype.canPlayType;
    HTMLMediaElement.prototype.canPlayType = function (type) {
      return type === "audio/amr" || type === "audio/amr-wb" ? "probably" : canPlayType.call(this, type);
    };
  });
  const shared = {
    device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "vowifi",
    action: "record", status: "recorded", has_audio: true,
  };
  await page.route("**/api/calls?*", (route) => route.fulfill({
    json: { items: [
      { ...shared, id: 2, caller: "Narrowband caller", audio_format: "amr" },
      { ...shared, id: 1, caller: "Wideband caller", audio_format: "awb" },
    ] },
  }));
  // The test browser's codec check is synthetic. A missing file still leaves
  // the corresponding original download available.
  await page.route("**/api/calls/*/audio?inline=1", (route) => route.fulfill({ status: 404 }));
  await signIn(page, "/calls");
  for (const entry of [
    { id: 2, caller: "Narrowband caller", label: "AMR", extension: "amr" },
    { id: 1, caller: "Wideband caller", label: "AMR-WB", extension: "awb" },
  ]) {
    await callRow(page, entry.caller).getByRole("button").click();
    const details = callDetails(page);
    await expect(details.getByText(entry.label, { exact: true })).toBeVisible();
    const download = details.getByRole("link", { name: "Download recording" });
    const url = `/api/calls/${entry.id}/audio`;
    await expect(download).toHaveAttribute("href", url);
    await expect(download).toHaveAttribute("download", `call-${entry.id}.${entry.extension}`);
    await expect(details.locator("audio")).toHaveAttribute("src", `${url}?inline=1`);
    await expect(details.getByRole("alert")).toHaveCount(0);
    await details.getByRole("button", { name: "Play recording", exact: true }).click();
    await expect(details.getByRole("alert")).toHaveText("Could not play the recording. Try downloading the original file.");
    await expect(download).toHaveAttribute("href", url);
  }
});

test("combines device, search and status filters and replaces stale call details", async ({ page }) => {
  const devices = [
    { id: "north", name: "North modem", running: true, healthy: true, modem: { iccid: "8901234567890123456" } },
    { id: "south", name: "South modem", running: true, healthy: true, modem: { iccid: "8901234567890123457" } },
  ];
  const shared = { received_at: "2026-12-15T02:13:00Z", environment: "cellular", device_id: "north", iccid: devices[0].modem.iccid };
  const history = [
    { ...shared, id: 3, caller: "+12025550103", action: "reject", status: "rejected", has_audio: false },
    { ...shared, id: 2, caller: "+12025550102", action: "record", status: "recorded", has_audio: true, audio_format: "wav" },
    { ...shared, id: 1, caller: "+12025550101", device_id: "south", iccid: devices[1].modem.iccid,
      action: "ignore", status: "received", has_audio: false },
  ];
  await page.route("**/api/devices", (route) => route.fulfill({ json: { data: { devices } } }));
  let query: { device: string | null; q: string | null; filter: string | null } | undefined;
  await page.route("**/api/calls?*", (route) => {
    const params = new URL(route.request().url()).searchParams;
    const device = params.get("device_id");
    const q = params.get("q");
    const filter = params.get("filter");
    query = { device, q, filter };
    const items = history.filter((call) =>
      (!device || call.device_id === device) && (!filter || call.status === filter) &&
      (!q || [call.caller, call.iccid, call.device_id].some((value) => value.includes(q))),
    );
    return route.fulfill({ json: { items } });
  });

  await signIn(page, "/calls");
  const rows = callList(page).getByRole("listitem");
  const download = callDetails(page).getByRole("link", { name: "Download recording" });
  const search = page.getByPlaceholder("Search number, ICCID or device ID", { exact: true });
  await expect(search).toHaveAttribute("type", "search");
  await expect(rows).toHaveCount(3);
  expect(query).toEqual({ device: null, q: null, filter: null });

  await search.fill(devices[1].modem.iccid);
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText("+12025550101");
  expect(query).toEqual({ device: null, q: devices[1].modem.iccid, filter: null });
  await search.fill("north");
  await expect(rows).toHaveCount(2);
  expect(query).toEqual({ device: null, q: "north", filter: null });
  await search.clear();
  await expect(rows).toHaveCount(3);

  await page.getByRole("button", { name: "North modem", exact: true }).click();
  await expect(rows).toHaveCount(2);
  await expect(callRow(page, "+12025550101")).toHaveCount(0);
  expect(query).toEqual({ device: "north", q: null, filter: null });
  await search.fill("+120255501");
  await expect.poll(() => query).toEqual({ device: "north", q: "+120255501", filter: null });
  await page.getByRole("button", { name: "With recordings", exact: true }).click();
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText("+12025550102");
  await expect(download).toHaveAttribute("download", "call-2.wav");
  expect(query).toEqual({ device: "north", q: "+120255501", filter: "recorded" });

  await page.getByRole("button", { name: "Rejected", exact: true }).click();
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText("+12025550103");
  await expect(download).toHaveCount(0);
  expect(query).toEqual({ device: "north", q: "+120255501", filter: "rejected" });
  await page.getByRole("button", { name: "All calls", exact: true }).click();
  await expect(rows).toHaveCount(2);
  await search.clear();
  await expect.poll(() => query).toEqual({ device: "north", q: null, filter: null });
  await page.getByRole("button", { name: "South modem", exact: true }).click();
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText("+12025550101");
  expect(query).toEqual({ device: "south", q: null, filter: null });
});

test("mobile opens details on demand and returns to the filtered list at the same call", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const calls = Array.from({ length: 24 }, (_, index) => ({
    id: 24 - index, caller: `+120255501${String(24 - index).padStart(2, "0")}`,
    device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "vowifi",
    action: "record", status: "recorded", has_audio: true, audio_format: "wav",
  }));
  await page.route("**/api/calls?*", (route) => {
    const q = new URL(route.request().url()).searchParams.get("q") ?? "";
    return route.fulfill({ json: { items: calls.filter((call) => call.caller.includes(q)) } });
  });
  await signIn(page, "/calls");
  const list = callList(page);
  const details = callDetails(page);
  const search = page.getByPlaceholder("Search number, ICCID or device ID", { exact: true });
  await expect(list.getByRole("listitem")).toHaveCount(24);
  await expect(details).toBeHidden();
  await search.fill("+1202555011");
  await expect(list.getByRole("listitem")).toHaveCount(10);
  const selected = callRow(page, "+12025550110");
  await selected.getByRole("button").click();
  await expect(list).toBeHidden();
  await expect(details.getByRole("link", { name: "Download recording" })).toHaveAttribute("download", "call-10.wav");
  await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(details).toBeHidden();
  await expect(search).toHaveValue("+1202555011");
  await expect(list.getByRole("listitem")).toHaveCount(10);
  await expect(selected).toBeInViewport();
});

test("outgoing automatic calls cannot be added or rerun from the browser", async ({ page }) => {
  await page.route("**/api/devices", (route) => route.fulfill({
    json: { data: { devices: [{ id: "dev1", name: "Modem", modem: { iccid: "8901234567890123456" } }] } },
  }));
  await page.route("**/api/devices/dev1/esim", (route) => route.fulfill({ json: { data: { profiles: [] } } }));
  await page.route("**/api/automatic-tasks", (route) => route.fulfill({
    json: { data: { tasks: [{
      id: 1, name: "Archived call job", task_type: "call", enabled: true, device_id: "dev1",
      profile_iccid: "8901234567890123456", environment: "vowifi", interval_days: 1,
      run_time: "10:00", retry_count: 0, notify: false, last_status: "success",
    }] } },
  }));

  await signIn(page, "/automatic-tasks");
  const legacy = page.getByRole("row").filter({ hasText: "Archived call job" });
  await expect(legacy.getByText("Legacy Outgoing Call Task")).toBeVisible();
  await expect(legacy.getByRole("switch")).toHaveCount(0);
  await expect(legacy.getByRole("button", { name: "Run Now" })).toHaveCount(0);
  await expect(legacy.getByRole("button", { name: "Edit" })).toHaveCount(0);
  await expect(legacy.getByRole("button", { name: "Delete" })).toBeVisible();

  await page.getByRole("button", { name: "Add Task" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Send Message", exact: true }).click();
  await expect(page.getByRole("button", { name: "Register on cellular network only" })).toBeVisible();
  await expect(page.getByRole("button", { name: /dial|outgoing call|auto hang up/i })).toHaveCount(0);
});

test("schedules a cellular data task with an HTTPS address", async ({ page }) => {
  await page.route("**/api/devices", (route) => route.fulfill({
    json: { data: { devices: [{ id: "dev1", name: "Modem", modem: { iccid: "8901234567890123456" } }] } },
  }));
  await page.route("**/api/devices/dev1/esim", (route) => route.fulfill({ json: { data: { profiles: [] } } }));
  let created: Record<string, unknown> | undefined;
  await page.route("**/api/automatic-tasks", (route) => {
    if (route.request().method() === "POST") created = route.request().postDataJSON();
    return route.fulfill({ json: { data: { tasks: [] } } });
  });

  await signIn(page, "/automatic-tasks");
  await page.getByRole("button", { name: "Add Task" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("textbox").first().fill("Keep SIM alive");
  await dialog.getByRole("button", { name: "Send Message", exact: true }).click();
  await page.getByRole("button", { name: "Use cellular data" }).click();
  const address = dialog.locator('input[type="url"]');
  await address.fill("http://example.com/");
  await dialog.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByText("Enter an address that starts with https://")).toBeVisible();
  expect(created).toBeUndefined();
  await address.fill("https://example.com/");
  await dialog.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => created).toMatchObject({
    task_type: "cellular_data", environment: "cellular", payload: { url: "https://example.com/" },
  });
});

test("refreshes visible call records silently without interrupting older records or audio", async ({ page }) => {
  await page.clock.install();
  const shared = {
    device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "vowifi", action: "ignore",
    status: "received", has_audio: false,
  };
  const recording = {
    ...shared, id: 51, caller: "Recorded caller", action: "record", status: "recorded", has_audio: true, audio_format: "wav",
  };
  const latest = [
    recording,
    ...Array.from({ length: 49 }, (_, index) => ({ ...shared, id: 50 - index })),
  ];
  let latestRequests = 0;
  let releaseOlder!: () => void;
  const olderCanFinish = new Promise<void>((resolve) => { releaseOlder = resolve; });
  await page.route("**/api/calls?*", async (route) => {
    if (new URL(route.request().url()).searchParams.has("before_id")) {
      await olderCanFinish;
      return route.fulfill({ json: { items: [{ ...shared, id: 1, caller: "Older caller" }] } });
    }
    latestRequests++;
    const items = latestRequests === 1 ? latest : [
      { ...shared, id: 52, caller: "New caller" }, ...latest.slice(0, -1),
    ];
    return route.fulfill({ json: { items } });
  });
  await page.route("**/api/calls/51/audio", (route) => route.fulfill({ contentType: "audio/wav", body: silentWave(30) }));

  await signIn(page, "/calls");
  const list = callList(page);
  const details = callDetails(page);
  await expect(callRow(page, "Recorded caller")).toBeVisible();
  await details.getByRole("button", { name: "Play recording", exact: true }).click();
  const audio = details.locator("audio");
  await expect(audio).toHaveJSProperty("paused", false);
  const player = await audio.elementHandle();
  const olderRequest = page.waitForRequest((request) => request.url().includes("before_id=2"));
  await page.getByRole("button", { name: "Load More" }).click();
  await olderRequest;
  await page.clock.fastForward(5500);
  expect(latestRequests).toBe(1);
  releaseOlder();
  await expect(list.getByText("Older caller", { exact: true })).toBeVisible();

  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: true });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await page.clock.fastForward(6000);
  expect(latestRequests).toBe(1);

  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await expect(list.getByText("New caller", { exact: true })).toBeVisible();
  await expect(list.getByText("Older caller", { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Load More" })).toHaveCount(0);
  expect(await player.evaluate((node) => node.isConnected && !(node as HTMLAudioElement).paused)).toBe(true);
  await expect(audio).toHaveAttribute("src", "/api/calls/51/audio");
  await expect(details.getByRole("button", { name: "Pause recording", exact: true })).toBeVisible();
  await page.clock.fastForward(5500);
  await expect.poll(() => latestRequests).toBe(3);
});

test("fills missed pages and refreshes a pending call beyond the newest page", async ({ page }) => {
  const shared = {
    device_id: "dev1", received_at: "2026-12-15T02:13:00Z", environment: "vowifi",
    action: "ignore", status: "received", has_audio: false,
  };
  let backlogArrived = false;
  const cursors: string[] = [];
  await page.route("**/api/calls?*", (route) => {
    const params = new URL(route.request().url()).searchParams;
    const cursor = Number(params.get("before_id") ?? Infinity);
    const limit = Number(params.get("limit"));
    cursors.push(`${cursor}/${limit}`);
    const newest = backlogArrived ? 121 : 60;
    const end = Math.min(newest, cursor - 1);
    return route.fulfill({
      json: {
        items: Array.from({ length: Math.min(end, limit) }, (_, index) => {
          const id = end - index;
          if (id !== 1) return { ...shared, id, caller: `Caller ${id}` };
          return {
            ...shared, id, caller: "Original pending caller", action: "record",
            status: backlogArrived ? "recorded" : "recording", has_audio: backlogArrived, audio_format: "wav",
          };
        }),
      },
    });
  });

  await signIn(page, "/calls");
  await page.getByRole("button", { name: "Load More" }).click();
  const list = callList(page);
  const pending = callRow(page, "Original pending caller");
  await expect(pending.getByText("Recording", { exact: true })).toBeVisible();
  await pending.getByRole("button").click();
  const download = callDetails(page).getByRole("link", { name: "Download recording" });
  await expect(download).toHaveCount(0);

  backlogArrived = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(list.getByText("Caller 121", { exact: true })).toBeAttached();
  await expect(list.getByText("Caller 67", { exact: true })).toBeAttached();
  await expect(list.getByRole("listitem")).toHaveCount(121);
  await expect(pending.getByText("Recorded", { exact: true })).toBeAttached();
  await expect(download).toHaveAttribute("download", "call-1.wav");
  await expect(page.getByRole("button", { name: "Load More" })).toHaveCount(0);
  expect(cursors).toEqual(expect.arrayContaining(["11/50", "72/50", "22/50"]));
});
