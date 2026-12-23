import type { Skill } from "../../lib/types";

type Timing = { scheduleType: "once" | "daily" | "weekly"; runAt: string; timeOfDay: string; weekdays: number[] };

export function schedulePayload<T extends Timing>(form: T, fullControlConfirmed: boolean) {
  const { runAt, timeOfDay, weekdays, ...common } = form;
  const schedule = form.scheduleType === "once" ? { runAt }
    : form.scheduleType === "weekly" ? { timeOfDay, weekdays } : { timeOfDay };
  return { ...common, ...schedule, fullControlConfirmed };
}

export type ScheduleSkillScan = { skills: Skill[]; status: "complete" | "partial" | "failed" };

export function unlistedSkills(selected: string[], available: Skill[]) {
  const names = new Set(available.map((item) => item.name));
  return selected.filter((name) => !names.has(name));
}
