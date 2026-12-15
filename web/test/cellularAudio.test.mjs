import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";

const source = await readFile(new URL("../src/lib/deviceTypes.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ES2022, target: ts.ScriptTarget.ES2022 },
});
const { supportsCellularAudio, validCellularAudioInput } =
  await import(`data:text/javascript;base64,${Buffer.from(compiled.outputText).toString("base64")}`);

test("cellular recording accepts explicit ALSA hardware addresses or blank", () => {
  for (const input of [undefined, "", " ", "hw:0,0", " plughw:Modem-1_2,999 ", "hw:CARD=Modem,DEV=0", "plughw:CARD=2,DEV=1", "hw:" + "a".repeat(32) + ",0"]) {
    assert.equal(validCellularAudioInput(input), true, input);
  }
  for (const input of ["default", "pulse", "file:/tmp/test", "hw:1", "plughw:,0", "hw:2,0,1", "hw:0,10\nfoo", "hw:CARD=Modem,0", "hw:Modem,DEV=1", "hw:1,1000", "hw:" + "a".repeat(33) + ",0"]) {
    assert.equal(validCellularAudioInput(input), false, input);
  }
});

test("only cellular modems expose the downlink setting", () => {
  for (const deviceType of ["pcie_ec20_ec25", "dji_4g", "wifi_410", "ml307", "zxic"]) {
    assert.equal(supportsCellularAudio({ deviceType, deviceBackend: "qmi" }), true, deviceType);
  }
  assert.equal(supportsCellularAudio({ deviceType: "usb_sim_reader", deviceBackend: "at" }), false);
  assert.equal(supportsCellularAudio({ deviceType: "wifi_410", deviceBackend: "pcsc" }), false);
  assert.equal(supportsCellularAudio({ deviceType: "", deviceBackend: "at" }), false);
});
