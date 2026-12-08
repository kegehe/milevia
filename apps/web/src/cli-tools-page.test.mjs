import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

// 管理页的几条硬要求（docs/42 §8.2、docs/43 §6）：
//   1. "正在读取 / 无法检测 / 真的没有"三档必须分开渲染（工具目录本身也是三态）；
//   2. "不可安装"的各档理由文案各不相同；
//   3. 判据全部来自服务端，页面不重判一遍。
// 这些都属于"合并了也不会报错，但用户会被支去做错事"的类型，所以用源码断言钉住。
//
// **断言前先剥注释**：注释里出现同一个字符串会让 doesNotMatch 空转，也会让 match
// 在"代码已经改坏、注释还留着"时假绿。
//
// ⚠️ 2026-09-23 这一轮把页面从"卡片流"改成了网格工具箱（每个工具一张等宽卡片），
// 同时把**判据搬到了 `lib/cli-tools-view.ts`**。所以本文件里凡是"判据"类的断言都改成了
// **两段式**：① 页面里不许再出现那份判据；② 它必须在模型里、且有真的调用去验它
// （`lib/cli-tools-view.test.ts`）。只写①会退化成"删掉了就算过"。

const raw = await readFile(new URL("./pages/CliToolsPage.tsx", import.meta.url), "utf8");
const css = await readFile(new URL("./pages/cli-tools.css", import.meta.url), "utf8");
const app = await readFile(new URL("./DesktopApp.tsx", import.meta.url), "utf8");
const dashboard = await readFile(new URL("./pages/DashboardPage.tsx", import.meta.url), "utf8");
const model = await readFile(new URL("./lib/cli-diagnosis.ts", import.meta.url), "utf8");
const view = await readFile(new URL("./lib/cli-tools-view.ts", import.meta.url), "utf8");

function stripComments(source) {
  return source.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
}

const code = stripComments(raw);
const viewCode = stripComments(view);
const modelCode = stripComments(model);

test("工具清单来自服务端目录，页面里不写死工具 ID", () => {
  // 页面遍历的是 registry 的目录（连 loaded / error 一起拿：只取 entries 的话，
  // "还没读到"与"读失败"都会渲染成"一个工具都没有"）。
  assert.match(code, /useAgentCatalogState\(\)/);
  assert.match(code, /catalog\.entries\.map\(\(entry\) => \{/);
  for (const forbidden of ['"claude-code"', '"codex"']) {
    assert.ok(!code.includes(forbidden), `页面里出现了写死的工具 ID ${forbidden}`);
  }
});

test("三档状态分开渲染，且「无法检测」不说成「未安装」", () => {
  assert.match(code, /viewState === "loading"/);
  // 通道失败：独立分支、独立文案，并明确否认"未安装"。
  assert.match(code, /viewState === "ready" && view && !view\.probeOk/);
  assert.match(code, /这不是"工具未安装"/);
  // 工具目录自己也是三态：读失败 / 还没读到 / 真的没有。
  assert.match(code, /catalog\.error/);
  assert.match(code, /!catalog\.loaded/);
  assert.match(code, /已读到工具目录，但里面没有工具/);
  // 「还没读到目录」这一档渲染的是**骨架卡**（2026-09-24 起）：那一刻连工具名都还没有，
  // 所以它是全页唯一还该用占位的地方（目录一到就画真卡片）。
  assert.match(code, /!catalog\.loaded[\s\S]{0,90}cli-tools-skeleton/);
  // 反面：不许把"读不到"直接渲染成工具的"未安装"徽标。
  assert.doesNotMatch(code, /probeError[^\n]*未安装/);
});

test("「正在读取」用骨架行，但它必须带一个可读的名字", () => {
  // 纯灰块对读屏和文本断言都是"什么都没有" —— 那就等于把"正在读"写成了"没有"。
  assert.match(code, /cli-tools-skeleton/);
  assert.match(code, /role="status" aria-label="正在读取这台机器上的工具"/);
  assert.match(css, /\.cli-tools-skeleton-card \{/);
});

test("「真的没有」的空态是卡片式且带下一步动作，不是一行灰字", () => {
  assert.match(code, /cli-tools-empty/);
  assert.match(code, /没有可管理的执行环境/);
  // 空态里必须有能点的下一步。
  const block = code.slice(code.indexOf("cli-tools-empty"), code.indexOf("cli-tools-empty") + 600);
  assert.match(block, /<button/, "空态必须给下一步动作");
});

test("能不能安装的判据只有一个来源：模型，而且页面不许再判一遍", () => {
  // ① 模型里那份必须是三件事都看（只看 runtime.installed 的话，Node 16 与 npm 缺失
  //    这两种情况都会亮出"安装"按钮，而服务端的闸门会拒）。
  assert.match(viewCode, /Boolean\(input\.item\?\.installSupported\)/);
  assert.match(viewCode, /Boolean\(input\.runtime\?\.npmVersion\)/);
  assert.match(viewCode, /input\.runtime\?\.meetsMinimumFor\?\.includes\(input\.entry\.id\)/);
  // ② 页面自己不许**判**这件事。判据的形态是 `meetsMinimumFor.includes(id)` 或
  //    `Boolean(runtime?.npmVersion)` 这种"拿它当闸门"的写法；页面只允许把服务端给的
  //    读数**显示**出来（"满足 2 / 3 个工具"、"npm 10.9.2"）。所以这里禁的是判断形态，
  //    而不是这两个字段名 —— 把字段名一律禁掉会让"显示服务端给的读数"也变成违规，
  //    那是另一种形态的错（页面被迫自己再算一遍）。
  assert.doesNotMatch(code, /meetsMinimumFor\?\.includes/, "页面里又判了一遍「够不够用」");
  assert.doesNotMatch(code, /Boolean\(runtime\?\.npmVersion\)/, "页面里又判了一遍「有没有 npm」");
  // 升级那两档更是判断，页面里一次都不该出现。
  // `preflight.installOk` 是 2026-10-09 补进这一列的：页面此前自己写了一遍
  // `preflight && !preflight.installOk`，而那正好是 `preflightNote` 自带守卫的取反 ——
  // 同一件事两处判，且守的那一处（模型）改了，页面这块会把话静默藏掉。
  for (const forbidden of ["autoUpdatable", "upgradeNeedsGrant", "preflight.upgradeOk", "preflight.installOk"]) {
    assert.ok(!code.includes(forbidden), `页面里又出现了判据字段 ${forbidden}（它只该在 lib/cli-tools-view.ts 里）`);
  }
  // ③ 页面确实通过模型算卡片。
  assert.match(code, /buildToolCard\(\{/);
});

test("四档「不可安装」的理由各不相同，且都来自模型（页面不自己拼）", () => {
  assert.match(viewCode, /item\.installBlockedReason/);
  assert.match(viewCode, /需要先安装 Node\.js 运行时/);
  assert.match(viewCode, /随包的 npm 不可用/);
  assert.match(viewCode, /请先升级运行时/);
  // 未授权那一档也是模型里的（不是让界面去认理由文案里有没有"授权"两个字）。
  assert.match(viewCode, /尚未授权在这台主机上安装/);
  assert.doesNotMatch(viewCode, /installBlockedReason\?\.(includes|match)/);
  assert.doesNotMatch(code, /installBlockedReason\?\.(includes|match)/);
});

test("不能应用内升级时给手动命令，不给出点了必失败的按钮", () => {
  // 判据在模型里，一处：`updateDecision`。
  assert.match(viewCode, /function updateDecision/);
  assert.match(viewCode, /if \(!item\.autoUpdatable\)/);
  assert.match(viewCode, /需在目标环境手动执行 \$\{entry\.commandName\} update/);
  // 两条提示互斥："平台不支持升级"与"授权还没给"是两回事，同时出现用户不知道该做哪个。
  assert.match(viewCode, /if \(item\.upgradeNeedsGrant\)/);
  // ⚠️ 这一条是这一轮补的：**预检必须进升级按钮的判据**。原先只看了 autoUpdatable 与
  //    upgradeNeedsGrant，于是"预检说升级也不行"与"升级按钮亮着"同屏，按钮必失败。
  assert.match(viewCode, /if \(preflight && !preflight\.upgradeOk\)/);
  assert.match(viewCode, /canUpdate: update\.primary\?\.kind === "update"/);
  // 反过来：页面上那个按钮只认模型给的 primary，不再自己看任何判据。
  assert.match(code, /card\.primary && <button/);
  assert.doesNotMatch(code, /hasUpdate/);
});

test("有任务在进行时不给操作入口", () => {
  // operation=running 时服务端会返回 409，界面不该亮出按钮。
  assert.match(viewCode, /item\?\.operation === "running"/);
  assert.match(viewCode, /该工具上已有任务在进行/);
});

test("未授权时不给安装/升级按钮，且授权入口只给一处", () => {
  // 跨端安装会在别人的机器上执行 npm 并落一整套运行时，未授权时服务端会 403。
  assert.match(code, /\{!view\?\.remoteInstallAllowed/);
  assert.match(code, /允许在此主机安装/);
  // 授权入口只给一处（运行依赖那一栏）：每个工具再各来一个同义按钮，
  // 未授权的机器上会出现 N+1 个"允许在此主机安装"。
  assert.equal((code.match(/允许在此主机安装/g) ?? []).length, 1);
});

test("安装与升级都要先确认，且确认框里点明目标环境", () => {
  assert.match(code, /pending && <div className="backdrop"/);
  assert.match(code, /目标环境：<b>\{environmentLabel\}<\/b>/);
  assert.match(code, /平台自己的工具链目录/);
  assert.match(code, /不需要管理员权限/);
  assert.match(code, /校验官方 SHA256/);
});

test("路由与首页入口都已接上", () => {
  assert.match(app, /const CliToolsPage = lazy\(\(\) => import\("\.\/pages\/CliToolsPage"\)\);/);
  assert.match(app, /<Route path="\/cli-tools" element=\{<CliToolsPage \/>\} \/>/);
  assert.match(dashboard, /navigate\("\/cli-tools"\)/);
  assert.match(dashboard, /<CliToolsIcon \/>/);
  assert.match(dashboard, /function CliToolsIcon\(\)/);
});

test("入口名只有一个来源：首页那两颗字与页面标题一模一样", () => {
  // 名字改过一次（「CLI 工具」→「AI 工具」→「Cli管理」），而两处容易只改一处。
  // 断言钉的是**两处相等**这件事本身，不钉具体名字 —— 下次改名只要两处一起动就仍然绿。
  assert.match(code, /<h1 className="cli-tools-title">([^<]+)<\/h1>/);
  const pageName = code.match(/<h1 className="cli-tools-title">([^<]+)<\/h1>/)[1];
  // span 允许带 className（方案 A 图标化后入口文字挂 .action-label，桌面端由 CSS 收起）。
  assert.match(dashboard, new RegExp(`<CliToolsIcon \\/><span( className="[^"]*")?>${pageName}</span>`),
    `首页入口写的名字与页面标题不一致（页面是「${pageName}」）`);
  assert.match(dashboard, new RegExp(`title="${pageName}"`), "入口的 title 没跟着改");
  // 反面：旧名字不许在入口上残留（`title` 或那两颗字任意一处）。
  for (const stale of ["AI 工具", "CLI 工具"]) {
    assert.ok(!dashboard.includes(`<span>${stale}</span>`), `入口还写着旧名字「${stale}」`);
    assert.ok(!dashboard.includes(`title="${stale}"`), `入口的 title 还写着旧名字「${stale}」`);
  }
  // 页面标题里也不许再出现旧名字。
  assert.doesNotMatch(code, /<h1[^>]*>[^<]*AI 工具/);
});

test("顶栏：返回是圆钮、标题带终端徽标、只有「重新检查」一颗动作", () => {
  // 2026-09-25 顶栏改版（docs/42 §27，方案 B「单行精致」）：行结构不动，只做层级。
  // 返回收成圆形图标钮（纯导航）：可读名靠 aria-label，不再是一颗文字按钮。
  assert.match(code, /className="cli-tools-back" aria-label="返回首页"/);
  // 标题前有终端徽标（纯装饰，可读名在 h1 —— 徽标不许携带可读名，免得读屏念两遍）。
  assert.match(code, /className="cli-tools-badge" aria-hidden="true"/);
  // 「重新检查」前的 ↻ 是纯装饰（aria-hidden），可读名只在按钮文字上。
  assert.match(code, /cli-tools-refresh-glyph" aria-hidden="true">↻/);
  // CSS 尺寸本身钉死（手感阈值教训：只断言"类名存在"挡不住数值漂移）。
  assert.match(css, /\.cli-tools-back \{[^}]*width: 38px; height: 38px;/);
  assert.match(css, /\.cli-tools-back \{[^}]*border-radius: 50%/);
  assert.match(css, /\.cli-tools-badge \{[^}]*width: 27px; height: 27px;/);
  assert.match(css, /\.cli-tools-title \{ margin: 0; font-size: 17\.5px;/);
  // 顶栏内的样式必须带 `.cli-tools-shell` 前缀：style.css 的 `.dashboard-bar > div`
  // 与 `.dashboard-bar > div > span`（(0,1,1)/(0,1,2)）会压掉无前缀的 (0,1,0) ——
  // 实测 env 轨道 gap 变 16px。2026-09-25 复查修正，这里钉住前缀本身。
  assert.match(css, /\.cli-tools-shell \.cli-tools-bar-actions \{[^}]*gap: 12px/);
  assert.match(css, /\.cli-tools-shell \.cli-tools-env \{[^}]*gap: 2px/);
  assert.ok(!css.includes("\n.cli-tools-env {"), "环境选择器的无前缀选择器还在（gap 会被 .dashboard-bar > div 压成 16px）");
  // 反面：「读数 今天 09:12」那一行已按用户要求删掉（文字与代码都不留，2026-09-25）。
  assert.ok(!code.includes("cli-tools-when"), "顶栏还在渲染读数时刻");
  assert.ok(!code.includes("readingMoment"), "页面又去算读数时刻了");
  assert.ok(!css.includes(".cli-tools-when"), "读数时刻的样式还留着");
});

test("运行依赖仪表行：徽标 + 大数字满足度 + 状态点，竖线分隔全部退场", () => {
  // 2026-09-25 依赖区改版（docs/42 §28，方案 C「仪表行」）。
  // 徽标是纯装饰，可读名在 b 里；「没装」档徽标转灰（data-tone），不冒充"装好了"的绿。
  assert.match(code, /className="cli-tools-dep-mark" aria-hidden="true"/);
  assert.match(code, /cli-tools-dep-mark" data-tone="missing" aria-hidden="true"/);
  // 满足度是这一栏存在的理由：大数字读数。页面只**显示**服务端的数（.length），
  // 不许出现判断形态（meetsMinimumFor.includes 已有别的断言禁着）。
  assert.match(code, /cli-tools-dep-meter">\s*<b>\{runtime\.meetsMinimumFor\?\.length \?\? 0\} \/ \{cards\.length\}<\/b>/);
  // 更新状态是读数不是动作：状态点走 data-tone 三档（ok 绿 / update 琥珀 / unknown 灰，
  // 后者 = 服务端没取到版本索引，latestVersion 为空）。**判据与文案在模型里**
  // （`runtimeDepLine`），页面只把它的两个返回值放上去 —— 2026-09-29 之前页面自己写着
  // `updateAvailable ? "update" : "ok"`，于是"读不到最新版本"被写成"已是最新"。
  assert.match(code, /cli-tools-dep-state" data-tone=\{depLine\?\.tone\}/);
  assert.match(code, /\{depLine\?\.text\}/);
  assert.doesNotMatch(code, /data-tone=\{runtime\.updateAvailable \? "update" : "ok"\}/);
  assert.match(css, /\.cli-tools-dep-state\[data-tone="update"\]/);
  assert.match(css, /\.cli-tools-dep-state\[data-tone="unknown"\]/);
  assert.match(css, /\.cli-tools-dep-mark\[data-tone="missing"\]/);
  // 反面：旧的竖线分隔与「依赖」小标签整体退场，不许残留。
  assert.ok(!code.includes("cli-tools-sep"), "竖线分隔符还在用");
  assert.ok(!code.includes("cli-tools-dep-tag"), "「依赖」小标签还在");
  assert.ok(!css.includes(".cli-tools-sep"), "竖线分隔符的 CSS 规则还在");
  assert.ok(!css.includes(".cli-tools-dep-tag"), "「依赖」小标签的 CSS 规则还在");
  // 授权入口仍在依赖栏下面单独一处（2026-09-24 修的那个 bug，不许回归）。
  assert.match(code, /\{!view\?\.remoteInstallAllowed && <p className="cli-tools-dep-grant">/);
  // 没装分支的原因文案与兜底不许丢（2026-09-25 复查补钉）。
  assert.match(code, /installBlockedReason \|\| "CLI 工具要通过 npm 安装，需要先装好它。"/);
  // 确认弹窗里写具体的下载源与托管位置（2026-09-25 复查修正：这两个事实此前全页零渲染，
  // view.ts 却一直带着字段 —— 「算了但没人读」）。只显示，不判。
  assert.match(code, /runtimeCatalog\?\.source \? <><code>\{runtimeCatalog\.source\}<\/code>/);
  assert.match(code, /runtime\?\.managedPath \? <>（<code>\{runtime\.managedPath\}<\/code>）<\/>/);
});

test("运行依赖那一行：读数与升级按钮同源，且授权门只挡按钮不挡读数（2026-10-09）", () => {
  // 修的是一个用户报得出的症状（未授权的 WSL 上）：那一行写着「可升级到 24.21.0」，
  // 按钮不渲染，而且**那一行一个字都不解释**。根因是判据分裂 —— 页面自己数三个条件
  // （installSupported && updateAvailable && remoteInstallAllowed），而那句读数只看
  // updateAvailable。所以这条用例钉的是**同源**：判据、文案、按钮三件事一起由模型给。
  //
  // ⚠️ 两段式（本文件的老规矩）：① 页面里不许再出现那份判据；② 它必须在模型里、
  // 且有真的调用去验它（lib/cli-tools-view.test.ts 五个状态逐条钉）。
  assert.match(code, /runtimeDepLine\(runtime, Boolean\(view\?\.remoteInstallAllowed\)\)/);
  assert.match(code, /const depAction = depLine\?\.action;/);
  assert.match(code, /\{depAction && <button/);
  // 按钮文案仍由模型给的 label 承担；只在**这一栏真的在装**时换成「安装中…」+ 转圈。
  assert.match(code, /\{runtimeInstalling \? pendingActionText\(depAction\)\.button : depAction\.label\}/);
  // 动作种类**照模型给的发**，页面不自己写死一个 kind（否则将来依赖条长出第二种动作时，
  // TS 一声不响，页面照样发 install-runtime）。
  assert.match(code, /setPending\(\{ kind: depAction\.kind \}\)/);
  // 反面：页面里不许再有第二份口径。**判据按"页面不许读那个读数"来钉，不认写法的顺序与
  // 空格** —— 2026-10-09 独立复查指出：原先那条 `!code.includes("runtime.installSupported
  // && runtime.updateAvailable")` 只认那一种字面量与那一种先后，把条件换个顺序重写
  // （`runtime.updateAvailable && runtime.installSupported && …`）就整体漏过。
  // 现在 `updateAvailable` / `latestVersion` 都只该在模型里被读，页面一个都不许碰 ——
  // 无论它将来怎么排列组合那三个条件，只要再判一次就会在这里红。
  assert.ok(!code.includes("runtime.updateAvailable"), "页面又自己读 updateAvailable 了（那一行说什么、给不给按钮只能由模型判）");
  assert.ok(!code.includes("runtime.latestVersion"), "页面又自己读 latestVersion 了（按钮文案由模型给）");
  // ⚠️ 授权那一位**必须按 `view` 传**：漏传（或写成恒真的字面量）等于把"未授权"当成
  // "可以升"，于是按钮亮起来而服务端会 403（runtime_install.go:291 那道闸门，
  // 接口层自己拒）。上面那条正则把 `Boolean(view?.remoteInstallAllowed)` 钉死，
  // 写成 `true` 就失配 —— 不必再补一条同义的反面断言。
  //
  // 「没授权所以这颗按钮现在不给」只有一条措辞，两处（升级 / 重装）共用 —— 各写一句
  // 必然漂移成"同一件事两种说法"，而这一页的存在意义正是"别再让用户从噪音里挑信息"。
  assert.match(viewCode, /export const grantNeededReason = "需先授权在这台主机上安装";/);
  // 第二条同族缺陷（同一处修的）：授权门原先挡在**整段** npm 读数上
  // （`… && !runtime.npmVersion && view?.remoteInstallAllowed &&`），未授权时
  // "随包的 npm 不可用"这条机器事实跟着消失 —— 而它与授没授权无关。现在门只挡按钮。
  assert.match(code, /\{runtime\?\.installed && runtime\.installSupported && !runtime\.npmVersion &&\s*<p className="cli-tools-note">/);
  assert.ok(!code.includes("!runtime.npmVersion && view?.remoteInstallAllowed"), "那条 npm 读数又被授权门整段挡掉了");
  assert.match(code, /\{view\?\.remoteInstallAllowed\s*\?\s*<button className="secondary"/);
  // 重装入口还在，且它在**真的在装**时和上面那颗一样换成「安装中…」+ 转圈。
  assert.match(code, /\{runtimeInstalling \? pendingActionText\(\{ kind: "install-runtime" \}\)\.button : "重装"\}/);
  // 收回按钮时照那条缘由说清为什么，不写第二份措辞。
  assert.match(code, /\{grantNeededReason\}（见上）。/);
});

test("页脚那一整块已删，且没有事实因此失联", () => {
  // 2026-09-23 用户指出这三块是噪音：汇总那句、「这个页面是怎么判断的？」及其说明面板、
  // 「本次检查范围：Windows」。删它们的前提是**每一条都另有出口** —— 这个用例同时钉住
  // 那一半：不是"删干净就算过"，而是"删掉的东西在别处仍读得到"。
  for (const dead of ["cli-tools-foot", "cli-tools-scope", "cli-tools-explain"]) {
    assert.ok(!code.includes(dead), `页面里又长回了 ${dead}`);
    assert.ok(!css.includes(dead), `样式里还留着 .${dead}（没人命中的死规则）`);
  }
  assert.doesNotMatch(code, /tallyText|本次检查范围|这个页面是怎么判断的/);
  // 判据层里那对只服务页脚的函数也一并删了（"算了但没人读"本身就是缺陷）。
  assert.doesNotMatch(viewCode, /export function tallyText|export function tally\(/);

  // 出口一：环境名 —— 多环境时顶部的选择器，以及确认框里的「目标环境」。
  assert.match(code, /runnerLabel\(runner\)/);
  assert.match(code, /目标环境：<b>\{environmentLabel\}<\/b>/);
  // 出口二：「这次没查的部分」（runner 级那条的等价物是**逐工具**的 limitations）在抽屉里。
  assert.match(code, /openDiagnosis\.limitations\.length > 0/);
  assert.match(code, /openDiagnosis\.limitations\.map\(/);
  // 出口三：「上次检查」= 抽屉里每份报告的「诊断于 …」（报告是快照，时间不能丢）。
  assert.match(code, /diagnosisMetaLine\(openDiagnosis\)/);
  // 而「没事时每张卡自己写着已是最新」是那句汇总的替代品 —— 它必须在。
  assert.match(viewCode, /已是最新，不用管它/);
  // ⚠️ 唯一**不能**跟着一起删的那块仍然在首屏（全页的"我们不知道"）。
  assert.match(code, /这次没检查成功/);
});

test("执行环境标签只念机器名，页面里不再出现服务端的内部叫法", () => {
  // 服务端的 `name` 是 "Windows Local Runner" / "WSL Local Runner (Ubuntu)" 这种内部叫法，
  // 而这一页只需要回答"是哪台机器"。怎么念的判据在模型里（`runnerLabel`），页面只消费。
  assert.match(viewCode, /export function runnerLabel/);
  assert.match(code, /runnerLabel\(runner\)/);
  // 反面：页面里不许再直接读 `name`（那正是"标签里塞两个同义环境词"的来源）。
  assert.doesNotMatch(code, /runner\.name/, "页面里又出现了服务端的内部叫法");
  // 选择器每一项就是环境名本身，所以那套给 `<small>` 的两行布局必须跟着删掉 ——
  // 留着它就是一条没人命中的死规则。
  assert.doesNotMatch(css, /\.cli-tools-env-item small/);
});

test("先出页面、再填读数：卡片不等 /agents", () => {
  // 用户 2026-09-24 的原话：「应该是先出现页面然后再进行工具检查啊，而不是等等检查完成
  // 之后才出现页面」。判据层的落点是 `reading` 那一档 —— 它与"服务端没给这一行"
  // （`item === undefined`）是**两件不同的事**，合并就等于把"正在读"写成"读不到"。
  assert.match(viewCode, /if \(input\.reading\)/);
  assert.match(viewCode, /card\.currentText = "读取中…"/);
  assert.match(viewCode, /card\.statusText = "正在读取…"/);
  // 页面把"这台机器的读数还没到"整档交给它（含 idle / loading；error 走另一条分支）。
  assert.match(code, /const reading = viewState !== "ready"/);
  assert.match(code, /reading,/);
  // 反面：整页级的「正在读取执行环境…」不许回来 —— 它把页面按在 `/api/runners`
  // 回来为止（实测 1~2s），而执行环境名现在由顶栏选择器自己负责。
  assert.doesNotMatch(code, /正在读取执行环境…/);
  // 骨架只留给"连工具目录都还没到"那一档：那时没有名字可画，只能给占位。
  assert.match(code, /!catalog\.loaded[\s\S]{0,90}cli-tools-skeleton/);
});

test("样式：卡片右上角六档图标各不相同，且「没查成」与「未安装」一眼可分", () => {
  assert.match(css, /\.cli-tools-icon\[data-icon="ok"\]/);
  assert.match(css, /\.cli-tools-icon\[data-icon="update"\]/);
  assert.match(css, /\.cli-tools-icon\[data-icon="alert"\]/);
  assert.match(css, /\.cli-tools-icon\[data-icon="off"\]/);
  assert.match(css, /\.cli-tools-icon\[data-icon="unknown"\]/);
  assert.match(css, /\.cli-tools-icon\[data-icon="loading"\]/);
  // 虚线**只**出现在"没查成"那一档：图标是虚线圆，而「未安装」是实线灰。
  assert.match(css, /\.cli-tools-icon\[data-icon="unknown"\] \{ border-style: dashed/);
  assert.match(css, /\.cli-tools-icon\[data-icon="off"\] \{ border-color: #d4d9d5/);
  // 状态行同样四档分色，"没查成"那一档是虚线灰。
  assert.match(css, /\.cli-tools-status\[data-tone="ok"\]/);
  assert.match(css, /\.cli-tools-status\[data-tone="warn"\]/);
  assert.match(css, /\.cli-tools-status\[data-tone="bad"\]/);
  assert.match(css, /\.cli-tools-status\[data-tone="unknown"\][^}]*dashed/);
  // 动画必须配降级块，且降级块里要**显式列出同一个选择器**（本项目栽过三次）。
  assert.match(css, /@media \(prefers-reduced-motion: reduce\) \{\s*\.cli-tools-icon\[data-icon="loading"\] \{ animation: none; \}/);
  // 窄屏下动作按钮铺满。
  assert.match(css, /@media \(max-width: 680px\)[\s\S]*?\.cli-tools-card-actions \{ flex-direction: column;/);
});

test("「读取中」的卡片：读数与状态是流光占位条，不是三行灰字", () => {
  // 判据在模型：分支⓪给出独立的 loading 档（不复用 muted），页面才有东西可渲染。
  assert.match(viewCode, /card\.statusTone = "loading"/);
  assert.match(css, /\.cli-tools-readings dd\[data-tone="loading"\]/);
  assert.match(css, /\.cli-tools-status\[data-tone="loading"\]/);
  // 占位条是**实线**块：虚线只属于「没查成」一族 —— loading 档绝不能带 dashed。
  assert.doesNotMatch(css, /\.cli-tools-(readings dd|status)\[data-tone="loading"\][^}]*dashed/);
  // 流光动画 + 显式同选择器的降级块（本页约定第 4 条）。
  // ⚠️ 正则锚死「media 头直接跟 dd 选择器」：用 [\s\S]*? 懒匹配会从文件里第一个
  // media 块（icon 的）跨块凑出匹配 —— 降级块的头丢了它也照样绿，等于没断言。
  assert.match(css, /@keyframes cli-tools-shimmer/);
  assert.match(css, /@media \(prefers-reduced-motion: reduce\) \{\s*\.cli-tools-readings dd\[data-tone="loading"\]::before,\s*\.cli-tools-status\[data-tone="loading"\]::before \{ animation: none; \}/);
  // 没有动作条的那几档，最后一段不能贴着卡底。
  assert.match(css, /\.cli-tools-card > \.cli-tools-status:last-child[^}]*margin-bottom: 14px;/);
});

// ── 故障诊断（docs/43） ────────────────────────────────────────────────────

test("诊断结论的判据只有一份，页面不自己判定", () => {
  assert.match(model, /export function diagnosisTone/);
  // 兜底方向必须是"没查成"（unknown），**不能是"没问题"** —— 这是这套文案里最要紧的一句。
  assert.match(model, /default:\s*return "unknown";/);
  assert.match(code, /from "\.\.\/lib\/cli-diagnosis"/);
  // 反过来：页面里不许再有一份结论词汇表（原来那张 DIAGNOSIS_LABELS 表已随首屏不再
  // 显示"结论徽标"而删除，本项目对"算了但没人读"的处置是删掉而不是留着当摆设）。
  // ⚠️ 这里必须用**剥掉注释**的源码：注释里提到这个名字（解释为什么删它）会让
  // doesNotMatch 空转 —— 本文件开头那条纪律就是为这种情况写的。
  assert.doesNotMatch(modelCode, /DIAGNOSIS_LABELS/);
  assert.doesNotMatch(code, /diagnosisBadge|diagnosisLabel/);
});

test("诊断自身三档分开渲染，且「没查成」不说成「没问题」", () => {
  assert.match(code, /diagnoseState === "loading"/);
  assert.match(code, /diagnoseState === "error"/);
  assert.match(code, /这次没检查成功/);
  // 失败那一档必须明确否认"没有问题"——否则用户会以为这台机器一切正常。
  assert.match(code, /这不代表"没有问题"/);
  // 而"没查成"那一句必须留在**首屏**（它是全页唯一必须留在一线的"我们不知道"）。
  const warnIndex = code.indexOf("这次没检查成功");
  const drawerIndex = code.indexOf("cli-tools-detail");
  assert.ok(warnIndex > 0 && drawerIndex > 0 && warnIndex < drawerIndex,
    "「这次没检查成功」必须渲染在详情抽屉之前（它不能跟着排障素材一起被收起来）");
  // 服务端说"这一轮没详查"的工具要被消费，而不是当成"没有问题"。
  assert.match(code, /skippedDiagnoses\[key\]/);
  assert.match(code, /skippedDiagnosisText\(diagnoseChannel\?\.ok \?\? true\)/);
  assert.match(model, /本轮没有详查/);
  assert.match(model, /本轮没有检测这个工具/);
  // 通道状态必须被消费：不消费它，通道坏掉时每个工具都会被盖章"没有可疑迹象"。
  assert.match(code, /setDiagnoseChannel\(\{ ok: result\.probeOk/);
  assert.match(code, /diagnoseChannel\?\.ok === false/);
});

test("检测与列表是两条路：诊断不进列表热路径", () => {
  // 诊断要跑多次子进程、扫目录、读审计，所以它是按需端点，有独立的状态与代际。
  assert.match(code, /\/diagnostics`/);
  assert.match(code, /\/diagnose`/);
  assert.match(code, /diagnoseGeneration/);
  // 进页面后自动跑一次（管理页真的被打开时才深查）。
  // force 由那个触发点从 ref 取用（手动刷新才为 true）—— 见下面那条缓存用例。
  assert.match(code, /void runDiagnostics\(selectedRunner, force\)/);
  // 「最新版本」同理：它是逐工具去问 registry，所以也有独立代际。
  assert.match(code, /latestGeneration/);
  // ⚠️ 但它是**并发**发的，不是串行（2026-09-24 改）：瓶颈是到 registry 的网络，
  //    实测每次 1.9~3.1s，串行就是三条相加（约 8s，冷启动时撞上过一条 14.6s 的，
  //    合计 22.7s）。并发之后只等最慢的那条，先回来的卡先出结果 ——
  //    这正是"读数状态挂在卡片上"的意义。**别把这条改回串行**。
  assert.match(code, /await Promise\.all\(agentIDs\.map\(/);
  assert.doesNotMatch(code, /for \(const agentID of agentIDs\)/);
});

test("只有手动动作才绕过服务端读数缓存", () => {
  // 服务端把读数缓存住了（见 agent_readings.go）：进入页面那条路**不带** force，
  // 否则"一段时间内只检测一次"就落空了。
  assert.match(code, /void loadView\(selectedRunner\);/);
  // 手动动作都带：顶栏「重新检查」、error 重试、通道坏掉后的重试、写操作之后的刷新。
  assert.match(code, /onClick=\{\(\) => void refresh\(true\)\}/);
  assert.match(code, /await refresh\(true\)/);
  assert.match(code, /void loadView\(selectedRunner, true\)/);
  assert.match(code, /void runDiagnostics\(selectedRunner, true\)/);
  // force 必须真的发到三个端点上去 —— 只在页面上留个标记、不发出去等于没做。
  assert.match(code, /withForce\(`\/api\/runners\/\$\{encodeURIComponent\(runnerID\)\}\/agents`, force\)/);
  assert.match(code, /withForce\(`\/api\/runners\/\$\{encodeURIComponent\(runnerID\)\}\/diagnostics`, force\)/);
  assert.match(code, /check-update`, force\)/);
});

test("修复动作全部来自服务端，页面不硬编码动作名、也不重排顺序", () => {
  // 症状上的按钮就是服务端下发的 remedies（连 label/detail 都是服务端给的）。
  assert.match(code, /issue\.remedies\.length > 0/);
  assert.match(code, /issue\.remedies\.map\(\(remedy\) => <button/);
  assert.match(code, /\{remedy\.label\}/);
  // 请求体只复述服务端给的 id。
  assert.match(code, /remedies: action\.remedies\.map\(\(remedy\) => remedy\.id\)/);
  // 反面：页面里不许出现任何一个修复动作 id，也不许自己排序。
  // （`install-runtime` 不算 —— 那是"安装 Node 运行时"这个既有动作的 kind，
  //   与同名 remedy 只是字面撞车。）
  for (const forbidden of ["reinstall", "rebuild-shim", "restore-backup", "cleanup-interrupted"]) {
    assert.ok(!code.includes(forbidden), `页面里出现了硬编码的修复动作 id：${forbidden}`);
  }
  assert.doesNotMatch(code, /remedies\.sort\(/);
  assert.doesNotMatch(code, /remedyOrder/);
});

test("修不了的症状不给按钮，而是说清只能手动处理", () => {
  // 给一个点了没反应的按钮比不给更坏。
  assert.match(code, /这个症状平台不能自动修/);
  assert.match(viewCode, /这个问题平台不能自动修/);
  // 确认框里逐步列出将要做什么（用户点的是"改我机器"的动作）。
  assert.match(code, /cli-tools-confirm-steps/);
  assert.match(code, /服务端只会执行当前诊断允许的动作/);
  // 但**不许宣称执行顺序**：界面拿到的是"症状里出现动作的次序"，真正执行的次序由
  // 服务端 remedyOrder 定（可能正好相反）。说一句自己做不到的承诺比不说更坏。
  assert.doesNotMatch(code, /按下面的顺序执行/);
  assert.match(code, /实际先后由服务端按依赖关系安排/);
});

test("修复后换上新诊断，而不是只弹一句「修复完成」", () => {
  // 服务端回填的是修复后重跑的诊断；直接换上去，用户才能当场看出症状有没有消失。
  assert.match(code, /setDiagnoses\(\(current\) => \(\{ \.\.\.current, \[key\]: result\.diagnosis \}\)\)/);
  assert.match(code, /describeRepair\(result\.applied\)/);
  // 成败**消费服务端算好的那个**（`RepairResult.success`），前端不自己重算一遍 ——
  // 同一条规则在两处各实现一遍，改一处另一处不跟随。
  assert.match(code, /if \(result\.success\) toast\.success\(message\)/);
  assert.match(code, /else toast\.error\(message\)/);
  assert.doesNotMatch(code, /describeRepair\(result\.applied\)\.ok/);
});

test("「修复完成」之外还要说清解决了什么，以及谁没执行", () => {
  // 只说"修复完成"证明不了任何事 —— 差集才是证据（docs/43 §6.3）。
  // ⚠️ 差集必须在**换掉旧诊断之前**算，换完就只剩新报告了。
  assert.match(code, /const note = resolvedSummary\(resolvedIssues\(diagnoses\[key\], result\.diagnosis\)\)/);
  assert.match(code, /setResolvedNotes\(/);
  // ⚠️ 它必须渲染在详情抽屉**之外**：修好之后批量诊断会把该工具判为"不必详查"，
  // diagnosis 被移除 —— 放在抽屉里就永远看不见了，而那一刻正是最该看见它的时候。
  assert.match(code, /\{resolvedNotes\[key\] && <p className="cli-tools-resolved"/);
  const resolvedLine = code.indexOf("cli-tools-resolved");
  const drawerStart = code.indexOf("cli-tools-detail");
  assert.ok(resolvedLine > 0 && drawerStart > 0 && resolvedLine < drawerStart,
    "「已解决 N 项」必须排在详情抽屉之前（否则它被抽屉的渲染条件挡住）");
  assert.match(model, /export function resolvedIssues/);
  assert.match(model, /export function resolvedSummary/);
  // ⚠️ 差集必须挡掉"修复后那份没查成"：否则它会把**所有**旧症状判成"已解决"。
  assert.match(model, /if \(!isConclusiveDiagnosis\(after\)\) return \[\];/);
  // 「没执行」不能被算成「执行失败」——判据在模型里，页面只消费。
  assert.match(model, /!step\.ok && !step\.skipped/);
  assert.match(model, /另有 \$\{skipped\.length\} 个动作没执行/);
  // 跳过的理由不能混进"做成了什么"那一栏（它也带 detail，但那是"为什么没执行"）。
  assert.match(model, /step\.detail && !step\.skipped/);
  assert.match(css, /\.cli-tools-resolved \{/);
  // 而这条提示**只对那一次修复有效**：一发起新动作就要先清掉，否则它会一直挂着，
  // 说一件早已被后续变更推翻的事实。
  assert.match(code, /setResolvedNotes\(\(current\) => \(\{ \.\.\.current, \[staleKey\]: "" \}\)\)/);
});

test("服务端算好的每个字段都有渲染路径上的消费点", () => {
  // 「一份没查成的报告也是零症状」⇒ 空态必须看结论，不能只说"没有发现任何症状"。
  assert.match(code, /diagnosisEmptyText\(openDiagnosis\)/);
  assert.match(model, /export function diagnosisEmptyText/);
  // 报告是**快照**：必须写出什么时候测的，否则旧读数会被当成此刻的事实。
  assert.match(code, /diagnosisMetaLine\(openDiagnosis\)/);
  assert.match(model, /诊断于 \$\{when\}/);
  // 上次失败也要有时间，否则"上周那次"与"刚才那次"分不出来。
  assert.match(code, /diagnoseMoment\(openDiagnosis\.lastFailure\.createdAt\)/);
  // 预检：判据在模型/诊断层，页面只渲染那一句 —— 而且它同时是**升级按钮**的闸门
  // （见 lib/cli-tools-view.ts 的 updateDecision），所以两个字段都真的被读。
  assert.match(code, /preflightNote\(openDiagnosis\.preflight\)/);
  assert.match(model, /export function preflightNote/);
  assert.match(model, /if \(!preflight \|\| preflight\.installOk\) return ""/);
  // 抽屉那块「预检」由**算好的那句话**决定出不出现（有话说才出现），页面不再对着
  // installOk 重判一次（2026-10-09）。等价性由模型那两条用例钉着：
  // `preflightNote(undefined) === ""`、`preflightNote({installOk: true, …}) === ""`。
  assert.match(code, /const openPreflightNote = openDiagnosis \? preflightNote\(openDiagnosis\.preflight\) : "";/);
  assert.match(code, /\{openPreflightNote && <div className="cli-tools-diagnosis-block">/);
  assert.match(code, /\{openPreflightNote\}<\/p>/);
  assert.match(viewCode, /!preflight\.upgradeOk/);
  // 通道状态与 runnerId 也要消费（前者决定 skipped 的说法，后者校验响应归属）。
  assert.match(code, /result\.runnerId !== runnerID/);
  // `meetsMinimumFor` 与 `updateAvailable` 也都要有渲染路径上的消费点（依赖条那一处）。
  // 前者由页面直接读；后者 2026-10-09 起改由模型读（`runtimeDepLine` 拿它与另外两道闸门
  // 一起决定那一行说什么、按钮给不给），页面只渲染结论 —— 所以断言落在模型里。
  assert.match(code, /runtime\.meetsMinimumFor\?\.length/);
  assert.match(viewCode, /runtime\.updateAvailable/);
  assert.match(viewCode, /!runtime\.latestVersion/);
  // 运行时的 `installBlockedReason` 现在有两处出口：没装那一分支，以及"装了但这个环境
  // 装不了运行时"时那句缘由（后者是 2026-10-09 补的 —— 此前装了之后它全页零渲染）。
  assert.match(code, /runtime\?\.installBlockedReason/);
  assert.match(viewCode, /runtime\.installBlockedReason/);
});

test("样式：诊断面板四档观感各不相同，且变体一律走 data-*", () => {
  // 变体一律走 data-*：页面不许再拼动态类名 —— 拼出来的类名一旦取值出乎意料，
  // 就是个没人样式化的死类（而 data-* 至少能被 grep 到）。
  assert.doesNotMatch(code, /cli-tools-diagnosis-\$\{/);
  assert.doesNotMatch(code, /cli-tools-severity-\$\{/);
  assert.doesNotMatch(code, /cli-tools-icon-\$\{/);
  assert.doesNotMatch(code, /cli-tools-card-\$\{/);
  // 说明那一句也有两档观感，走 data-tone（不拼类名）。
  assert.match(code, /className="cli-tools-note" data-tone=\{card\.noteTone\}/);
  assert.match(css, /\.cli-tools-note\[data-tone="warn"\]/);
  assert.match(code, /className="cli-tools-severity" data-severity=\{issue\.severity\}/);
  assert.match(css, /\.cli-tools-severity\[data-severity="blocker"\]/);
  assert.match(css, /\.cli-tools-severity\[data-severity="warning"\]/);
  // 上次失败的原文要能看完（限高可滚），不能因为长就被截掉。
  assert.match(css, /\.cli-tools-failure \{[^}]*overflow: auto/);
  // 窄屏下"所有位置"那张表横向可滚，别把页面撑破。
  assert.match(css, /@media \(max-width: 680px\)[\s\S]*?\.cli-tools-paths \{ display: block; overflow-x: auto; \}/);
});

// ── 授权入口的可见性 ───────────────────────────────────────────────────────

test("授权入口**不藏在「运行时装没装」的分支里**", () => {
  // 2026-09-24 修的缺陷：那个按钮原先嵌在 `runtime?.installed ? … : …` 的 else 分支里，
  // 于是只在"运行时装没装 = 没装"时才渲染。远端机器上 Node 通常早就装好了 ——
  // 后果是每张工具卡都写着「尚未授权…」，而**页面上没有任何地方能授权**，
  // 所有工具因此永远没有「安装」按钮。
  //
  // 钉的是**形状**：它的守卫是单独的 `!view?.remoteInstallAllowed` —— 这种写法结构上
  // 不可能再嵌回那个三元式里（那正是缺陷的成因）。
  // 「只给一处」由上面那条既有用例数按钮文案守着，这里不重复数。
  assert.match(code, /\{!view\?\.remoteInstallAllowed && <p className="cli-tools-dep-grant">/);
  // 反面：那个三元式的 else 分支里不许再出现授权按钮 —— 它现在只给"已授权"才亮的东西
  // （未授权时点「安装运行时」必然 403，不该亮）。2026-09-25 仪表行改版后按钮守卫从
  // `&& <>{…三元}` 收成了单行 `&& runtime?.installSupported &&`，钉的是新形状。
  assert.match(code, /\{view\?\.remoteInstallAllowed && runtime\?\.installSupported &&/);
  // 样式要在（没有样式的类名是个死类）。
  assert.match(css, /\.cli-tools-dep-grant \{/);
});

// ── 手动安装（默认折叠 + 一键复制 / 官方说明入口）─────────────────────────

test("手动安装：默认折叠，命令来自模型，复制走统一入口", () => {
  // ① 默认折叠：原生 <details> **不带 open**（它就是"默认收起"的实现，
  //    加个 open 就变成默认展开了，而这一块是手册、不是这一屏的下一步）。
  assert.match(code, /<section className="cli-tools-body cli-tools-manual">/);
  assert.match(code, /<details>/);
  assert.doesNotMatch(code, /<details[^>]*\sopen/, "「手动安装」被改成默认展开了");
  assert.match(css, /\.cli-tools-manual > details > summary \{/);

  // 反面：那两句说明文字已按用户要求删掉（2026-09-25）—— 这一块只留标题与清单。
  assert.ok(!code.includes("cli-tools-manual-hint"), "折叠头里那句「平台装不了…」还在");
  assert.ok(!code.includes("装好之后点上面的"), "展开后那句「在 X 里执行…」还在");
  assert.ok(!css.includes(".cli-tools-manual-hint"), "说明文字的样式还留着（类名已成死类）");

  // ② 命令由模型拼，页面不拼命令（判据只有一处；模型那边有真的调用在验它）。
  assert.match(viewCode, /export function buildManualInstallRows/);
  assert.match(viewCode, /npm install -g \$\{entry\.npmPackage\}@latest/);
  assert.match(code, /buildManualInstallRows\(catalog\.entries\)/);
  // 页面里连包名都不该出现 —— 出现就意味着它又在拼命令了。
  // （注：确认框里那句 `将执行 npm install -g …` 是**说明动作**，不是拼命令，故只禁包名。）
  assert.doesNotMatch(code, /npmPackage/, "页面里自己拼了安装命令");

  // ③ 复制走 lib/clipboard 的统一入口，不另写一份（GitWorkbench / ProjectFileTree
  //    里那两份是重构前的重复品，别再长第三份）。
  assert.match(code, /import \{ copyToClipboard \} from "\.\.\/lib\/clipboard"/);
  assert.match(code, /await copyToClipboard\(command\)/);
  // 复制失败**不能**静默：用户会以为复制成功，粘出来是上一次的内容。
  assert.match(code, /无法复制命令/);
  // 反馈走 data-state（本页第 1 条约定：变体不拼类名）。
  assert.match(code, /className="secondary cli-tools-manual-copy"[\s\S]{0,80}data-state=\{manualCopy\[row\.id\]/);
  assert.match(css, /\.cli-tools-manual-copy\[data-state="copied"\]/);

  // ④ 原生分发的工具（Cursor CLI）平台不代装，也没有可复制的命令：只给目录里的
  //    官方安装说明。地址同样只从模型来，页面不拼。
  assert.match(viewCode, /INSTALL_KIND_NATIVE/);
  assert.match(viewCode, /kind: "docs", docsUrl: entry\.docsUrl/);
  assert.match(code, /row\.kind === "command" \?/);
  assert.match(code, /<ExternalLink[^>]*href=\{row\.docsUrl\}[^>]*>官方安装说明<\/ExternalLink>/);
  assert.doesNotMatch(code, /cursor\.com/, "页面里自己拼了官方安装地址");
});

test("手动安装：有意留在「探测不到」那道门之外", () => {
  // 通道探测不到（WSL 没起来 / SSH 连不上）恰恰是最需要自己上手装的时候，
  // 所以这一块**不能**跟着卡片区一起被 `view?.probeOk` 挡住。
  const sectionAt = code.indexOf('className="cli-tools-body cli-tools-manual"');
  assert.ok(sectionAt > 0, "找不到「手动安装」那一块");
  const guard = code.slice(Math.max(0, sectionAt - 120), sectionAt);
  assert.match(guard, /viewState === "ready" && manualRows\.length > 0/);
  assert.ok(!/probeOk/.test(guard), `它被 probeOk 挡住了：${guard}`);
});

test("详情抽屉不开场白；CodeBuddy 那句登录提示只给 CodeBuddy", () => {
  // 抽屉的素材本身就是排查用的，不用再念一遍（2026-09-26 用户点名删掉）。
  assert.doesNotMatch(code, /下面这些是给排查用的/);
  // 那句提示之前对**所有**工具无条件渲染，其它工具的登录面板里它是废话；
  // 但它不能整个删 —— CodeBuddy 走官方交互式授权，后端那条等价指引要等点过
  // 「发起登录」才经 loginInfo.message 出现（agent_login.go），这是事前唯一出口。
  assert.match(code, /loginAgent\.agentID === "codebuddy" && <p className="cli-tools-hintline">提示：CodeBuddy/);
});

// ── 卡片上的动作：主操作 + 需要登录时的「登录」+ 需要时的「详情」─────────────
//
// 背景（2026-10-08 用户报）：卡片上每张都挂一颗「详情」按钮，而抽屉里绝大多数素材
// （路径、证据、日志）在卡片上其实已经有了 —— 对健康卡那颗按钮没有信息量，还会在卡底
// 留下一条空动作条。处置：**健康卡不给「详情」**；需要登录的工具把「登录」摆到卡片上。
//
// 2026-10-09 补：删「详情」后又发现它删过头了 —— 抽屉的主入口只有顶部横幅，而横幅只
// 指向**第一张**命中的问题卡。于是"第 2 张要处理的卡"和 statusTone=unknown 的"没查成"
// 那一档再也没有入口，卡片文案却让用户"按详情里的证据手动处理"。现在：模型用
// `canOpenDetails` 单独说"这张卡的下一步就在抽屉里"（④ 修不了 / ⑤ 没查成 / ⑦ 读不到
// 最新版本），页面据此补一颗「详情」；健康卡照旧不给。抽屉不再是登录的入口。

test("抽屉入口：横幅给唯一那张问题卡，卡片在需要时自己补一颗「详情」", () => {
  // 横幅仍是"当前这张问题卡"的主入口。
  assert.match(code, /setOpenAgent\(banner\.agentID\)/);
  assert.match(code, /看看是什么问题/);
  // 但横幅只指向**第一张**命中的问题卡（bannerFor 用 find）。对"第 2 张要处理的卡"与
  // statusTone=unknown 的"这次没检查成功"档，卡片必须自己留一颗入口 —— 否则卡片文案让
  // 用户"按「详情」里的证据手动处理"，抽屉却没有任何入口。判据由模型给（canOpenDetails）。
  assert.match(code, /\{card\.canOpenDetails && <button type="button" className="secondary"/);
  const detailsAt = code.indexOf("{card.canOpenDetails && <button");
  assert.ok(detailsAt > 0, "找不到卡片上的「详情」入口");
  assert.match(code.slice(detailsAt, detailsAt + 260), /setOpenAgent\(card\.id\)/);
  assert.match(viewCode, /canOpenDetails: false/);
  assert.match(viewCode, /card\.canOpenDetails = true/);
  // ⚠️ 动作区带 border-top 与浅底：三颗按钮（主操作 / 登录 / 详情）**都 absent** 时整条不能
  //    渲染，否则"已是最新、不需要登录、无需详情"那张最常见的健康卡会留下一条空条。
  assert.match(code, /\{\(card\.primary \|\| card\.login \|\| card\.canOpenDetails\) && <div className="cli-tools-card-actions">/,
    "动作区没有做空档守卫，没有动作的卡片会留下一条空条");
});

test("「读不到最新版本」只写结论：服务端原文进抽屉，不许拼回状态行", () => {
  // 2026-10-16 用户报：卡片上写着一整句
  // 「读不到最新版本（任务执行失败，请查看任务日志后重试。：query latest …: exit status 1）」。
  // 那一层"任务执行失败…"前缀与本页无关（这条链路没有任务日志可看），而原文贴在卡片上
  // 要占两行、把结论淹掉。现在：状态行只放结论，原文走 `detailNotes` —— 卡片上的
  // 「详情」是它的唯一入口，所以 `canOpenDetails` 必须跟着给（见上面那条测试）。
  assert.match(viewCode, /card\.statusText = "读不到最新版本。"/);
  assert.doesNotMatch(viewCode, /读不到最新版本（/, "状态行又把服务端原文拼回来了");
  // 判据写成"状态行里不许出现读数原文"，而不是"状态行不许用模板串" —— 那句话本身
  // 允许插值（⑥「可以更新到 ${card.latestText}。」就是），错的只是把**错误原文**插进去。
  assert.doesNotMatch(viewCode, /statusText = [^;]*latest\.error/, "服务端原文被插进了状态行");
  assert.match(viewCode, /card\.detailNotes\.push\(`读不到的原因：\$\{latest\.error\}`\)/);
});

test("需要登录的工具把登录入口摆在卡片上，判据来自模型", () => {
  // 页面只渲染模型给的 `login`，不自己拼判据。页面里与"能不能登录"有关的唯一一处是
  // **该给哪些工具探登录态**（发起探测，不是渲染判据），而且只出现在那条 effect 里。
  assert.match(code, /\{card\.login && <button/);
  assert.match(viewCode, /authStatus === "logged_in"\) return "logged-in"/);
  const supportsLoginUses = code.match(/supportsLogin/g) ?? [];
  assert.equal(supportsLoginUses.length, 2, "查询与发起登录各读取一次服务端能力");
  assert.match(code, /entries\.filter\(\(entry\) => entry\.supportsAuthStatus \?\? entry\.supportsLogin\)/);
  assert.match(code, /loginCanStart && <button className="primary"/);
  // 点开的是登录面板：带进去的是**这个工具已有的结论**（已登录就别再让它点一次"检查"）。
  const loginAt = code.indexOf("{card.login && <button");
  assert.ok(loginAt > 0, "找不到卡片上的登录入口");
  const block = code.slice(loginAt, loginAt + 700);
  assert.match(block, /openLogin\(card\.id, card\.name\)/);
  assert.match(code, /const known = authStates\[`\$\{selectedRunner\}:\$\{agentID\}`\]/);
  assert.match(code, /setLoginAuth\(known \?\? ""\)/);
});

test("已登录就不给「登录」：卡片上是「已登录」牌子，且页面进入后自己探一次", () => {
  // 2026-10-23 用户反馈：终端里登录成功，卡片上还亮着一颗「登录」。
  assert.match(code, /card\.login === "logged-in" \? "已登录" : card\.login === "configured" \? "已配置认证" : "登录"/);
  assert.match(code, /loginAuth === "configured"/);
  assert.match(code, /setLoginNote\(authNotes\[/);
  assert.match(code, /cli-tools-auth-chip/);
  assert.match(css, /\.cli-tools-card-actions \.cli-tools-auth-chip\[data-state="logged-in"\]/);
  // 登录态是**另一个读数**（不进 /agents：那条接口是首屏瓶颈，而 qoder status 冷启动 7.5s），
  // 页面进入后并发探一次，谁先回来谁先上屏。
  assert.match(code, /login-status/);
  assert.match(code, /void readAuthStatus\(selectedRunner, item\.id\)/);
  // 手动「检查登录状态」必须 force，否则刚在浏览器里授权完、点一下还是旧的"未登录"。
  assert.match(code, /const agentID = loginAgent\.agentID;[\s\S]{0,200}readAuthStatus\(selectedRunner, agentID, true\)/);
  // 读不到 ≠ 未登录：探测失败那一档落到 unreadable（仍然给登录入口，但面板说判断不了）。
  assert.match(code, /catch[\s\S]{0,200}setAuthStates\(\(current\) => \(\{ \.\.\.current, \[key\]: "unreadable" \}\)\)/);
});

test("抽屉里不再重复给「登录」（两个入口做同一件事）", () => {
  const drawerAt = code.indexOf("cli-tools-detail");
  const pendingAt = code.indexOf("cli-tools-confirm-title");
  assert.ok(drawerAt > 0 && pendingAt > drawerAt, "找不到详情抽屉或它后面的确认框");
  // 只取**抽屉那一块**（到确认框为止）—— 后面的登录面板里当然有「发起登录」这些字。
  const drawer = code.slice(drawerAt, pendingAt);
  assert.doesNotMatch(drawer, />登录</, "抽屉里又出现了「登录」—— 它现在只在卡片上");
  assert.doesNotMatch(drawer, /supportsLogin/);
});


// ── 长任务进行中：说清"在做什么"，而且状态落在**发起它的那张卡**上 ─────────────
//
// 背景（2026-09-26 用户报）：点「升级 Claude Code」后界面报的是超时失败，而服务端其实
// 升级成功了（审计里那条是 succeeded 2.1.266 → 2.1.282）。根因有两层，这里钉的是前端
// 那一层：装/升级是**数十秒到数分钟级**的操作（docs/42 §4.4），而原先点完「确认」的
// 界面是"弹窗关掉、按钮置灰、页面上什么都不说" —— docs/42 §1.1 把「长任务进度：要有
// 进行中与结果」列为待补项，这一组断言就是补上的那一条。
//
// 2026-10-21 改口径：页面级那条「Windows：正在升级 X…」横幅去掉了 —— 它与卡片说的是
// 同一件事，却额外占一行、还把环境名念两遍。现在进行中只由卡片自己表达：按钮换成
// 「升级中…」+ 转圈，卡片边框轻抬一档。
//
// 超时预算那一层在 `api-timeout-retry.test.mjs`（长任务表）。

test("进行中要说清在做什么，而不是只把按钮置灰", () => {
  // ① 有一档"正在跑"的状态，且它带得出**是哪一次操作**（光一个 busy 布尔说不出在忙什么），
  //    以及**跑在哪台机器上** —— 顶栏可以切执行环境，而操作还在原来那台上跑。
  assert.match(code, /const \[running, setRunning\] = useState<\{ action: PendingAction; runnerID: string \} \| null>\(null\)/);
  assert.match(code, /setRunning\(\{ action, runnerID: selectedRunner \}\)/);
  assert.match(code, /setRunning\(null\)/);
  // 卡片按钮只在"操作发生的那个环境 + 那张卡"上变文案、转圈。
  assert.match(code, /running\.runnerID === selectedRunner && "agentID" in running\.action && running\.action\.agentID === card\.id/);
  // ② 进行中只落在卡片上：按钮带 aria-busy、里面有一圈转动指示器，卡片自身也标 data-busy。
  assert.match(code, /aria-busy=\{activeAction \? true : undefined\}/);
  assert.match(code, /activeAction && <span className="cli-tools-btn-spinner" aria-hidden="true"\/>/);
  assert.match(code, /data-busy=\{activeAction \? "true" : undefined\}/);
  assert.match(css, /\.cli-tools-btn-spinner \{/);
  assert.match(css, /\.cli-tools-card\[data-busy="true"\] \{/);
  assert.match(css, /\.cli-tools-shell button\[aria-busy="true"\] \{[^}]*display: inline-flex/);
  // ③ 页面级那条横幅不许回来：显示的是"哪台机器 + 正在做什么"，与卡片重复且多占一行。
  assert.doesNotMatch(code, /pendingRunningText/, "进行中横幅又回来了");
  assert.doesNotMatch(code, /data-tone="busy"/, "进行中横幅又回来了");
  assert.doesNotMatch(css, /\.cli-tools-banner\[data-tone="busy"\]/, "横幅的 busy 档样式还留着");
  // ④ 说法来自同一份（各写一遍就会有一天只剩一处改了）。两个动作词都必须在。
  assert.match(code, /function pendingActionText\(action: PendingAction\)/);
  assert.match(code, /button: "升级中…"/);
  assert.match(code, /button: "安装中…"/);
  assert.match(code, /pendingActionText\(pending\)\.title/);
  assert.match(code, /pendingActionText\(activeAction\)\.button/);
});

test("升级成功后报的是**版本变化**，不是一句「已升级」", () => {
  // 用户点这个按钮就是为了让版本号动。只报"已升级"的话，卡片上的版本号万一还没刷新，
  // 他没法分辨"升成功了"与"根本没升" —— 而服务端本来就把两个版本号回给了我们
  // （app.go 的 writeJSON: previousVersion / currentVersion）。
  const updateAt = code.indexOf("/agents/${encodeURIComponent(action.agentID)}/update");
  assert.ok(updateAt > 0, "找不到升级那一档");
  const block = code.slice(updateAt, updateAt + 700);
  assert.match(block, /previousVersion/, "升级那一档没有再读服务端回的 previousVersion");
  assert.match(block, /currentVersion/, "升级那一档没有再读服务端回的 currentVersion");
  assert.match(block, /→ \$\{result\.currentVersion\}/, "没有把 旧版本 → 新版本 说给用户");
  // 服务端没回版本号时退回原话，不能显示 "undefined → undefined"。
  assert.match(block, /: `\$\{name\} 已升级`/);
  // 安装那一档同理：说有版本号就说。
  const installAt = code.indexOf("/agents/${encodeURIComponent(action.agentID)}/install");
  assert.match(code.slice(installAt, installAt + 700), /installed\?\.version/);
});

// 两处**接线**断言（模型侧已有断言，这里钉"页面真的接上了"）：
//   · 横幅按钮：模型给不给 `actionLabel` 是一回事，页面有没有按它渲染是另一回事
//     —— 无条件渲染就等于"没有可修动作也给一颗只能打开抽屉的按钮"（2026-09-29 修）；
//   · 授权链接：桌面端 `target="_blank"` 点不动（两个窗口都 Deny 新窗口），
//     必须走 `ExternalLink`（它 invoke 宿主的 `open_external`）。
// 判据都取自源码文本，改回修复前这两条会红。
test("横幅按钮按 actionLabel 渲染，授权链接走 ExternalLink", () => {
  assert.match(code, /\{banner\.actionLabel && <button className="primary"/, "横幅按钮又变回无条件渲染");
  assert.match(code, /import \{ ExternalLink \} from "\.\.\/components\/ExternalLink"/, "CLI 页没有引入 ExternalLink");
  assert.match(code, /<ExternalLink href=\{loginInfo\.authUrl\}/, "授权链接没走 ExternalLink");
  assert.doesNotMatch(code, /<a href=\{loginInfo\.authUrl\}/, "授权链接又变回裸 <a>");
});

test("执行环境列表刷新后，选中的那台若已不在清单里就落回第一个", () => {
  // 留着那个 id，下一次读它必然 404；而只剩一个环境时选择器整块隐藏（runners.length > 1
  // 才渲染），页面于是卡在"读不到"上且无处可点 —— SSH 被断开/删除后就会这样。
  assert.match(code, /setSelectedRunner\(\(current\) => \{[\s\S]{0,200}list\.some\(\(item\) => item\.id === current\)/);
  assert.match(code, /return list\[0\]\?\.id \|\| "";/);
});

test("「查最新版本」只问服务端能回答的那些工具", () => {
  // 这个执行环境不提供该工具时（unsupported），服务端会回 404 —— 那是必然失败的请求。
  assert.match(code, /filter\(\(item\) => item\.updateSupported\)/);
  // 名单来自**这台机器的读数**而不是工具目录：目录里所有工具都在，而"这个环境提供
  // 哪些"只有读数知道。
  assert.ok(!code.includes("catalogKey"), "查最新版本的名单不该再来自工具目录");
});

test("登录面板与卡片都拦截迟到响应，检查时移除旧授权链接", () => {
  const login = code.slice(code.indexOf("const runLogin ="), code.indexOf("const readAuthStatus ="));
  assert.ok(login.includes("const isCurrent = authRequests.current.beginPanel()"));
  assert.ok(login.includes("if (isCurrent()) setLoginInfo(result)"));
  assert.ok(login.includes("if (isCurrent()) setLoginBusy(false)"));
  const reading = code.slice(code.indexOf("const readAuthStatus ="), code.indexOf("const checkLoginStatus ="));
  assert.ok(reading.includes("beginReading(runnerID, agentID)"));
  assert.equal(reading.split("if (!isCurrent()) return null").length - 1, 2);
  const check = code.slice(code.indexOf("const checkLoginStatus ="), code.indexOf("const openLogin ="));
  assert.ok(check.includes("setLoginInfo(null)"));
  assert.ok(check.includes("if (!isCurrent() || !result) return"));
  assert.ok(code.includes("return () => authRequests.current.closePanel();\n  }, [selectedRunner]);"));
  assert.doesNotMatch(code, /loginPanelAgent/, "仅 agentID 无法区分关闭重开同一工具");
});
