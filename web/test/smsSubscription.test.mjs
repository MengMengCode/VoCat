import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";

const source = await readFile(new URL("../src/components/sms/smsSubscription.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ES2022, target: ts.ScriptTarget.ES2022 },
});
const {
  SUBSCRIPTION_ACCENTS,
  buildIccidPhoneLookup,
  collectSubscriptionOptions,
  filterThreadsBySubscriptionAndQuery,
  resolveThreadHeaderMeta,
  resolveThreadSubscription,
  shouldShowSubscriptionBar,
  subscriptionAccentIndex,
} = await import(`data:text/javascript;base64,${Buffer.from(compiled.outputText).toString("base64")}`);

function makeThread(overrides = {}) {
  const peer = overrides.peer ?? "ExampleService";
  const lastMessage = overrides.lastMessage ?? "Your code is 123456";
  return {
    key: overrides.key ?? `k-${peer}-${overrides.iccid || overrides.localPhone || "x"}`,
    deviceId: overrides.deviceId ?? "usb-modem-1",
    lastDeviceName: overrides.lastDeviceName ?? "Quectel EC25",
    iccid: overrides.iccid ?? "",
    imsi: overrides.imsi ?? "",
    localPhone: overrides.localPhone ?? "",
    peerLower: String(peer).toLowerCase(),
    lastMessageLower: String(lastMessage).toLowerCase(),
    lastTs: overrides.lastTs ?? 1000,
    unread: Boolean(overrides.unread),
  };
}

test("same ICCID merges older phone-less threads into the discovered phone subscription", () => {
  const threads = [
    makeThread({ key: "t1", iccid: "8901000000000001111F", localPhone: "+66800000103", lastTs: 3000, unread: true }),
    makeThread({ key: "t2", iccid: "8901000000000001111", localPhone: "", peer: "CarrierInfo", lastTs: 2000 }),
    makeThread({ key: "t3", iccid: "8902000000000002222", localPhone: "+447700900101", lastTs: 2500 }),
  ];

  const lookup = buildIccidPhoneLookup(threads);
  const sub1 = resolveThreadSubscription(threads[0], lookup);
  const sub2 = resolveThreadSubscription(threads[1], lookup);
  assert.equal(sub1.id, "phone:+66800000103");
  assert.equal(sub2.id, "phone:+66800000103");
  assert.equal(sub2.label, "+66800000103");

  const options = collectSubscriptionOptions(threads, "Unknown number", lookup);
  assert.equal(options.length, 2);
  assert.equal(options[0].id, "phone:+66800000103");
  assert.equal(options[0].threadCount, 2);
  assert.equal(options[0].unreadCount, 1);
  assert.equal(options[1].id, "phone:+447700900101");
  assert.equal(shouldShowSubscriptionBar(options, "all"), true);
});

test("single subscription hides filter bar unless an explicit filter is active", () => {
  const threads = [makeThread({ localPhone: "+4915100000102" })];
  const options = collectSubscriptionOptions(threads, "Unknown number");
  assert.equal(options.length, 1);
  assert.equal(shouldShowSubscriptionBar(options, "all"), false);
  assert.equal(shouldShowSubscriptionBar(options, "phone:+447700900101"), true);
});

test("fallback SIM/IMSI labels and deterministic accent indices", () => {
  const simOnly = resolveThreadSubscription({ iccid: "8904000000000004444", imsi: "", localPhone: "" });
  assert.equal(simOnly.id, "iccid:8904000000000004444");
  assert.equal(simOnly.label, "SIM ···4444");
  assert.ok(simOnly.accentIndex >= 0 && simOnly.accentIndex < SUBSCRIPTION_ACCENTS.length);
  assert.equal(simOnly.accentIndex, subscriptionAccentIndex("iccid:8904000000000004444"));

  const imsiOnly = resolveThreadSubscription({ iccid: "", imsi: "310260000001234", localPhone: "" });
  assert.equal(imsiOnly.id, "imsi:310260000001234");
  assert.equal(imsiOnly.label, "IMSI ···1234");

  const unknown = resolveThreadSubscription({ iccid: "", imsi: "", localPhone: "" });
  assert.equal(unknown.id, "unknown");
  assert.equal(unknown.known, false);
});

test("filtering supports subscription selection and searching by local phone or ICCID", () => {
  const threads = [
    makeThread({ key: "uk", localPhone: "+447700900101", iccid: "8902000000000002222", peer: "ServiceA" }),
    makeThread({ key: "de", localPhone: "+4915100000102", iccid: "8903000000000003333", peer: "ServiceB" }),
    makeThread({ key: "hk", localPhone: "+85251000104", iccid: "8904000000000004444", peer: "ServiceC" }),
  ];

  const onlyDe = filterThreadsBySubscriptionAndQuery(threads, "phone:+4915100000102", "");
  assert.deepEqual(onlyDe.map((t) => t.key), ["de"]);

  const byPhoneDigits = filterThreadsBySubscriptionAndQuery(threads, "all", "8525100");
  assert.deepEqual(byPhoneDigits.map((t) => t.key), ["hk"]);

  const byIccidTail = filterThreadsBySubscriptionAndQuery(threads, "all", "02222");
  assert.deepEqual(byIccidTail.map((t) => t.key), ["uk"]);
});

test("thread header meta preserves local phone even when a specific device is selected", () => {
  const activeThread = makeThread({
    deviceId: "usb-modem-1",
    lastDeviceName: "Quectel EC25",
    iccid: "8901000000000001111",
    localPhone: "+66800000103",
  });
  const devices = [{ id: "usb-modem-1", name: "Quectel EC25" }];

  const singleDeviceMeta = resolveThreadHeaderMeta({
    activeThread,
    selectedDevice: "usb-modem-1",
    devices,
  });
  assert.equal(singleDeviceMeta.subscription?.label, "+66800000103");
  assert.equal(singleDeviceMeta.deviceLabel, "Quectel EC25");

  const allDevicesMeta = resolveThreadHeaderMeta({
    activeThread,
    selectedDevice: "all",
    devices,
  });
  assert.equal(allDevicesMeta.subscription?.label, "+66800000103");
  assert.equal(allDevicesMeta.deviceLabel, "Quectel EC25");
});
