import assert from "node:assert/strict";
import test from "node:test";
import { schedulePayload, unlistedSkills } from "./schedule-form.ts";
import type { Skill } from "../../lib/types";

test("切换或编辑定时任务只提交当前类型的时间字段", () => {
  const common = { title: "定时检查", skills: ["run-checks"] };
  const input = { ...common, runAt: "2032-06-01T09:00", timeOfDay: "09:00", weekdays: [1, 2, 3, 4, 5] };
  const expected = { ...common, fullControlConfirmed: false };
  assert.deepEqual(schedulePayload({ ...input, scheduleType: "daily" }, false), { ...expected, scheduleType: "daily", timeOfDay: "09:00" });
  for (const weekdays of [input.weekdays, []]) {
    assert.deepEqual(schedulePayload({ ...input, scheduleType: "once", weekdays }, false), { ...expected, scheduleType: "once", runAt: input.runAt });
  }
  assert.deepEqual(schedulePayload({ ...input, scheduleType: "weekly" }, true), {
    ...common, fullControlConfirmed: true, scheduleType: "weekly", timeOfDay: "09:00", weekdays: input.weekdays,
  });
});

test("离线和部分技能扫描都保留已选项，恢复时不重复展示", () => {
  const selected = ["base", "plugin"];
  const available = [{ name: "base" }, { name: "plugin" }] as Skill[];
  assert.deepEqual(unlistedSkills(selected, []), ["base", "plugin"]);
  assert.deepEqual(unlistedSkills(selected, available.slice(0, 1)), ["plugin"]);
  assert.deepEqual(unlistedSkills(selected, available), []);
  assert.deepEqual(selected, ["base", "plugin"]);
});
