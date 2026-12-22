import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";

const source = await readFile(new URL("../src/components/sms/mmsModel.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ES2022, target: ts.ScriptTarget.ES2022 },
});
const { formatMmsSize, mmsNotice, mmsPartKind } = await import(
  `data:text/javascript;base64,${Buffer.from(compiled.outputText).toString("base64")}`
);

test("MMS parts fall back to a download when they cannot be shown", () => {
  const kind = (contentType, inline, playable = true) => mmsPartKind({ contentType, inline }, () => playable);
  assert.equal(kind("text/plain", false), "text");
  assert.equal(kind("image/png", true), "image");
  assert.equal(kind("image/svg+xml", false), "file");
  assert.equal(kind("audio/amr", true, false), "file");
  assert.equal(kind("audio/mpeg", true), "audio");
  assert.equal(kind("video/mp4", true), "video");
});

test("every missing MMS explains itself and a retrieved one does not", () => {
  assert.equal(mmsNotice({ status: "ready", reason: "" }), "");
  assert.equal(mmsNotice({ status: "pending", reason: "" }), "正在下载");
  assert.notEqual(
    mmsNotice({ status: "failed", reason: "download_failed" }),
    mmsNotice({ status: "pending", reason: "download_failed" }),
  );
});

test("MMS sizes are readable", () => {
  assert.equal(formatMmsSize(900), "900 B");
  assert.equal(formatMmsSize(229252), "224 KB");
  assert.equal(formatMmsSize(1572864), "1.5 MB");
});
