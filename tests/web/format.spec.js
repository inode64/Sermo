// Parity harness for the canonical duration formatter: the SAME case table
// drives units.HumanizeDuration (internal/units/units_test.go) and fmtDuration
// here, so the daemon and the web UI cannot drift apart silently.
const { test, expect } = require("@playwright/test");
const path = require("path");
const { pathToFileURL } = require("url");

const cases = require("../../internal/units/testdata/duration_cases.json");
const formatURL = pathToFileURL(path.join(__dirname, "..", "..", "internal", "web", "src", "format.js")).href;

test("fmtDuration matches the shared Go parity table", async () => {
  const fmt = await import(formatURL);
  expect(cases.length).toBeGreaterThan(0);
  for (const c of cases) {
    expect(fmt.fmtDuration(c.seconds), `fmtDuration(${c.seconds})`).toBe(c.want);
    expect(fmt.parseDurationSeconds(c.want), `parseDurationSeconds(${c.want})`).toBe(Math.max(c.seconds, 0));
  }
});

test("duration helpers route through fmtDuration", async () => {
  const fmt = await import(formatURL);
  expect(fmt.fmtDuration(-5)).toBe("0s");
  expect(fmt.fmtDuration(NaN)).toBe("");
  expect(fmt.fmtSince(7400 * 1000)).toBe("2h 3m 20s");
  // Clock-relative helpers: allow one second of skew between Date.now() calls.
  expect(fmt.fmtUntilShort(new Date(Date.now() + 400 * 1000).toISOString())).toMatch(/^in 6m (39|40)s$/);
  expect(fmt.fmtAge(new Date(Date.now() - 400 * 1000).toISOString())).toMatch(/^6m 4[01]s ago$/);
  // Ages beyond a day keep the absolute UTC timestamp fallback.
  expect(fmt.fmtAge(new Date(Date.now() - 2 * 86400 * 1000).toISOString())).toMatch(/ UTC$/);
});

test("fmtCountdown spells every non-zero unit down to seconds", async () => {
  const fmt = await import(formatURL);
  for (const [seconds, want] of [
    [0, "0s"], [-3, "0s"], [59, "59s"], [60, "1m"], [3605, "1h 5s"],
    [86400 + 30, "1d 30s"], [2 * 86400 + 3 * 3600 + 4 * 60 + 5, "2d 3h 4m 5s"], [7199.9, "1h 59m 59s"],
  ]) {
    expect(fmt.fmtCountdown(seconds), `fmtCountdown(${seconds})`).toBe(want);
  }
  expect(fmt.fmtCountdown(NaN)).toBe("");
});

test("small signed values keep their sign only when a digit survives", async () => {
  const fmt = await import(formatURL);
  expect(fmt.fmtNum(-0.001)).toBe("0");
  expect(fmt.fmtNum(-1234.5)).toBe("-1,234.5");
  // A clock offset is read to the millisecond, as the daemon's own reading is.
  expect(fmt.fmtMetricValue(-0.0034, "s")).toBe("-0.003 s");
  expect(fmt.fmtMetricValue(90, "s")).toBe("90 s");
});

test("severity helpers rank the daemon's scale", async () => {
  const fmt = await import(formatURL);
  expect(fmt.severityLevels).toEqual(["debug", "info", "warning", "error", "critical"]);
  expect(fmt.severityRank("critical")).toBeGreaterThan(fmt.severityRank("error"));
  // An unset or unknown grade is an error, never an advisory.
  expect(fmt.severityRank("")).toBe(fmt.severityRank("error"));
  expect(fmt.severityRank("urgent")).toBe(fmt.severityRank("error"));
  for (const level of ["debug", "info", "warning"]) expect(fmt.isAdvisorySeverity(level), level).toBe(true);
  for (const level of ["error", "critical", "", undefined]) expect(fmt.isAdvisorySeverity(level), String(level)).toBe(false);
});
