import { expect, it } from "vitest";
import {
  budgetStandardMinutes,
  formatMinutes,
  formatUsageMonth,
  formatUsageReset,
  nextUsageMonth,
  remainingStandardMinutes,
  shareStandardMinutes,
  usedStandardMinutes,
} from "../src/client/lib/agora-usage";

it("rounds used up and remaining down without drifting from the budget", () => {
  expect(usedStandardMinutes(43115.28)).toBe(719);
  expect(remainingStandardMinutes(43115.28, 600000)).toBe(9281);
  expect(usedStandardMinutes(43115.28) + remainingStandardMinutes(43115.28, 600000))
    .toBe(budgetStandardMinutes(600000));
  expect(usedStandardMinutes(-1)).toBe(0);
  expect(remainingStandardMinutes(600001, 600000)).toBe(0);
  expect(budgetStandardMinutes(600000)).toBe(10_000);
});

it("reports a short share as one minute only once it spent something", () => {
  expect(shareStandardMinutes(0)).toBe(0);
  expect(shareStandardMinutes(1)).toBe(1);
  expect(shareStandardMinutes(60)).toBe(1);
  expect(shareStandardMinutes(61)).toBe(2);
});

it("moves the reset across the year and localizes both labels", () => {
  expect(nextUsageMonth("2026-12")).toBe("2027-01");
  expect(nextUsageMonth("2027-01")).toBe("2027-02");
  expect(formatUsageMonth("2026-12", "zh-CN")).toBe("2026年12月");
  expect(formatUsageReset("2026-12", "zh-CN")).toBe("2027年1月1日");
  expect(formatUsageMonth("2026-12", "en")).toBe("December 2026");
  expect(formatUsageReset("2026-12", "en")).toBe("January 1, 2027");
});

it("groups thousands for display", () => {
  expect(formatMinutes(9281)).toBe("9,281");
});
