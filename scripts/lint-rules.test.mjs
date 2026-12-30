import assert from "node:assert/strict";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { ESLint } from "eslint";

const eslint = new ESLint({ cwd: fileURLToPath(new URL("../", import.meta.url)) });
const webFixture = "apps/web/src/lint-fixture.jsx";
const sdkFixture = "packages/sdk/src/lint-fixture.jsx";

async function lint(source, filePath = webFixture) {
  const [result] = await eslint.lintText(source, { filePath });
  return result.messages.map(({ ruleId, severity }) => [ruleId, severity]);
}

test("统一下拉和确认框的规则拦截浏览器原生控件", async () => {
  assert.deepEqual(await lint("const dropdown = <select />; document.createElement('SELECT');"), [
    ["no-restricted-syntax", 2],
    ["no-restricted-syntax", 2],
  ]);
  assert.deepEqual(await lint("confirm('继续？'); globalThis['confirm']('继续？');"), [
    ["no-restricted-globals", 2],
    ["no-restricted-globals", 2],
  ]);
  assert.deepEqual(await lint("window.confirm('继续？')", sdkFixture), [["no-restricted-globals", 2]]);
  assert.deepEqual(await lint("const dropdown = <CustomSelect />; function ask(confirm) { confirm(); }"), []);
});

test("Web 外链必须使用平台适配，SDK 和同名局部对象可以正常调用", async () => {
  assert.deepEqual(await lint("open('/'); window['open']('/'); self.open('/'); globalThis.open('/');"),
    Array.from({ length: 4 }, () => ["no-restricted-globals", 2]));
  assert.deepEqual(await lint("window.open('/')", sdkFixture), []);
  assert.deepEqual(await lint("function f(window, open) { window.open(); open(); }"), []);

  for (const target of ['"_blank"', '"_BLANK"', "{'_blank'}", "{`_blank`}"]) {
    assert.deepEqual(await lint(`const link = <a href="https://example.com" target=${target}>详情</a>`),
      [["no-restricted-syntax", 2]]);
  }
  assert.deepEqual(await lint('const link = <ExternalLink href="https://example.com" target="_blank">详情</ExternalLink>;'), []);
});

test("Hooks 误用和没有可访问名称的按钮会报错", async () => {
  assert.deepEqual(await lint("function View({ enabled }) { if (enabled) useEffect(() => {}); return null; }"),
    [["react-hooks/rules-of-hooks", 2]]);
  assert.deepEqual(await lint('const icon = <button><svg aria-hidden="true" /></button>;'),
    [["jsx-a11y/control-has-associated-label", 2]]);
  assert.deepEqual(await lint('const icon = <button aria-label="关闭"><svg aria-hidden="true" /></button>;'), []);
});
