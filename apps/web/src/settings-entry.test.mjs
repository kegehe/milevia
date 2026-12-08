import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const [appSource, desktopSource, dashboardSource] = await Promise.all([
  readFile(new URL("./App.tsx", import.meta.url), "utf8"),
  readFile(new URL("./DesktopApp.tsx", import.meta.url), "utf8"),
  readFile(new URL("./pages/DashboardPage.tsx", import.meta.url), "utf8"),
]);

test("设置页已注册到应用路由", () => {
  for (const source of [appSource, desktopSource]) {
    assert.match(source, /const SettingsPage = lazy\(\(\) => import\("\.\/pages\/SettingsPage"\)\)/);
    assert.match(source, /<Route path="\/settings" element=\{<SettingsPage\s*\/>\}\s*\/>/);
  }
});

test("首页提供可访问的设置入口", () => {
  assert.match(dashboardSource, /title="设置"/);
  assert.match(dashboardSource, /aria-label="设置"/);
  assert.match(dashboardSource, /navigate\("\/settings"\)/);
});

test("移动网页的设置深链接进入移动入口并返回远程页", () => {
  assert.match(appSource, /const location = useLocation\(\);/);
  assert.match(appSource, /const mobileRoute = pathname === "\/mobile" \|\| pathname === "\/mobile\/settings";/);
  assert.match(appSource, /<Route path="\/mobile\/settings" element=\{<SettingsPage homePath="\/mobile" \/>\} \/>/);
});
