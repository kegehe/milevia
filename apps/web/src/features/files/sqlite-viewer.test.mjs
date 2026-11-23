import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const source = await readFile(new URL("./SqliteViewer.tsx", import.meta.url), "utf8");

test("invalid SQLite files return to the binary download view", () => {
  assert.match(source, /code === "sqlite_not_database"/);
  assert.match(source, /onNotDatabase\(\)/);
});

test("table changes invalidate an older page request", () => {
  assert.match(source, /<SqliteObjectPreview key=\{selected\}/);
  const objectPreview = source.slice(source.indexOf("function SqliteObjectPreview"));
  assert.match(objectPreview, /if \(signal\.aborted\) return;\s+if \(schema\) setColumns/);
  assert.match(objectPreview, /return \(\) => controller\.abort\(\);/);
});
