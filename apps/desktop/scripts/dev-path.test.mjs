import assert from "node:assert/strict";
import test from "node:test";
import { removeLauncherTestBins } from "./dev-path.mjs";

test("removes Conflux launcher test and mock bins from PATH", () => {
  const path = [
    "D:\\tools\\bin",
    "D:\\projects\\conflux\\target\\launcher_test_home\\bin",
    '"C:\\projects\\conflux\\target\\launcher_mock_home\\bin\\"',
    "D:\\npm-global",
  ].join(";");

  assert.equal(removeLauncherTestBins(path), "D:\\tools\\bin;D:\\npm-global");
});

test("preserves ordinary PATH entries", () => {
  const path = "D:\\tools\\bin;D:\\npm-global;C:\\Windows\\System32";

  assert.equal(removeLauncherTestBins(path), path);
});

test("preserves an empty PATH", () => {
  assert.equal(removeLauncherTestBins(""), "");
});
