import { describe, expect, it } from "bun:test";
import {
  barWords,
  columnChars,
  figureWords,
  isRunning,
  overdueBy,
  percentOf,
  progressWords,
  removedRuns,
  stageRunLink,
  ticketLink,
  timeWords,
  type RunningRun,
} from "./run";

const NOW = Date.UTC(2026, 2, 1, 12, 0, 0);

function run(minutes: number, limit: number): RunningRun {
  return {
    run: "run-1",
    attempt: 0,
    ticket: "DEMO-1",
    repo: "acme/widgets",
    stage: "building",
    claimed_at: new Date(NOW - minutes * 60_000).toISOString(),
    title: "",
    limit_minutes: limit,
  };
}

describe("isRunning", () => {
  it("accepts a run that carries a whole limit", () => {
    expect(isRunning({ runs: [run(5, 60)] })).toBe(true);
  });

  it("rejects a run without the id or the attempt a removal names", () => {
    const { run: _run, ...unnamed } = run(5, 60);
    const { attempt: _attempt, ...untried } = run(5, 60);
    expect(isRunning({ runs: [unnamed] })).toBe(false);
    expect(isRunning({ runs: [untried] })).toBe(false);
  });

  it("reads a run whose removal stands in a way it does not know", () => {
    expect(isRunning({ runs: [{ ...run(5, 60), removal: "paused", ended: 1 }] })).toBe(true);
  });

  it("rejects the whole read for one run without a limit, with zero, a fraction or a string", () => {
    const { limit_minutes: _limit, ...bare } = run(5, 60);
    expect(isRunning({ runs: [run(5, 60), bare] })).toBe(false);
    expect(isRunning({ runs: [run(5, 0)] })).toBe(false);
    expect(isRunning({ runs: [run(5, 7.5)] })).toBe(false);
    expect(isRunning({ runs: [{ ...run(5, 60), limit_minutes: "90" }] })).toBe(false);
  });

  it("accepts a run whose progress is malformed, so one report cannot reject the read", () => {
    expect(isRunning({ runs: [{ ...run(5, 60), progress: { steps: "12" } }] })).toBe(true);
    expect(isRunning({ runs: [{ ...run(5, 60), progress: "no report" }] })).toBe(true);
  });
});

describe("percentOf", () => {
  it("rounds the share of the limit down", () => {
    expect(percentOf(0, 60)).toBe(0);
    expect(percentOf(47, 60)).toBe(78);
    expect(percentOf(71, 90)).toBe(78);
  });

  it("reads 80 from the minute that reaches it and 98 just below the limit", () => {
    expect(percentOf(48, 60)).toBe(80);
    expect(percentOf(72, 90)).toBe(80);
    expect(percentOf(59, 60)).toBe(98);
    expect(percentOf(89, 90)).toBe(98);
  });

  it("holds at 100 from the limit on", () => {
    expect(percentOf(60, 60)).toBe(100);
    expect(percentOf(61, 60)).toBe(100);
    expect(percentOf(113, 90)).toBe(100);
  });

  it("divides whole numbers, where a float quotient reads a percent short", () => {
    expect(percentOf(23, 5)).toBe(100);
    expect(percentOf(29, 100)).toBe(29);
    expect(percentOf(57, 100)).toBe(57);
  });
});

describe("overdueBy", () => {
  it("is zero at the limit and one a minute past it", () => {
    expect(overdueBy(89, 90)).toBe(0);
    expect(overdueBy(90, 90)).toBe(0);
    expect(overdueBy(91, 90)).toBe(1);
    expect(overdueBy(113, 90)).toBe(23);
  });
});

describe("figureWords", () => {
  it("reads the percent up to the limit and the minutes past it", () => {
    expect(figureWords(90, 90)).toBe("100%");
    expect(figureWords(91, 90)).toBe("overdue +1m");
    expect(figureWords(113, 90)).toBe("overdue +23m");
    expect(figureWords(66, 60)).toBe("overdue +6m");
  });
});

describe("timeWords", () => {
  it("reads minutes only, at any length, against the run's own limit", () => {
    expect(timeWords(41, 60)).toBe("41m of 60m");
    expect(timeWords(41, 90)).toBe("41m of 90m");
    expect(timeWords(113, 90)).toBe("113m of 90m");
    expect(timeWords(0, 60)).toBe("0m of 60m");
  });
});

describe("barWords", () => {
  it("names the minutes used and the share of the limit", () => {
    expect(barWords("DEMO-74", 76, 90)).toBe(
      "DEMO-74: 76 minutes used, 84 percent of the 90 minute limit",
    );
  });

  it("names the minutes past the limit with no percent", () => {
    expect(barWords("DEMO-71", 113, 90)).toBe(
      "DEMO-71: 113 minutes used, 23 minutes over the 90 minute limit",
    );
  });

  it("uses the singular for one minute", () => {
    expect(barWords("DEMO-1", 1, 60)).toBe(
      "DEMO-1: 1 minute used, 1 percent of the 60 minute limit",
    );
    expect(barWords("DEMO-1", 91, 90)).toBe(
      "DEMO-1: 91 minutes used, 1 minute over the 90 minute limit",
    );
  });
});

// A run's newest progress report, in the shape the endpoint serves it, phase included.
const REPORT = { phase: "build", steps: 14, lines: 128, age_seconds: 126 };

describe("progressWords", () => {
  it("reads the counts and the age in the app's ago form", () => {
    expect(progressWords(REPORT, NOW)).toEqual({
      lead: "Step 14 · 128 lines",
      age: "2m ago",
      stale: false,
      full: "Step 14 · 128 lines · 2m ago",
    });
  });

  it("uses the singular for one line and reads under a minute as just now", () => {
    expect(progressWords({ ...REPORT, steps: 1, lines: 1, age_seconds: 30 }, NOW)).toEqual({
      lead: "Step 1 · 1 line",
      age: "just now",
      stale: false,
      full: "Step 1 · 1 line · just now",
    });
  });

  it("reads exactly a minute as 1m ago", () => {
    expect(progressWords({ ...REPORT, age_seconds: 60 }, NOW).age).toBe("1m ago");
  });

  it("keeps the ago form up to six minutes, then reads no update for the age", () => {
    expect(progressWords({ ...REPORT, age_seconds: 360 }, NOW)).toEqual({
      lead: "Step 14 · 128 lines",
      age: "6m ago",
      stale: false,
      full: "Step 14 · 128 lines · 6m ago",
    });
    expect(progressWords({ ...REPORT, age_seconds: 361 }, NOW)).toEqual({
      lead: "Step 14 · 128 lines",
      age: "no update for 6m",
      stale: true,
      full: "Step 14 · 128 lines · no update for 6m",
    });
    expect(progressWords({ ...REPORT, age_seconds: 540 }, NOW).age).toBe("no update for 9m");
  });

  it("reads a stale age an hour old in the ago form's hours", () => {
    expect(progressWords({ ...REPORT, age_seconds: 3720 }, NOW).age).toBe("no update for 1h");
  });

  it("reads a handed-off report as checks running, stale past 190 whole minutes", () => {
    const h = { ...REPORT, phase: "handoff" };
    expect(progressWords({ ...h, age_seconds: 30 }, NOW)).toEqual({
      lead: "Build finished",
      age: "checks running",
      stale: false,
      full: "Build finished · checks running",
    });
    expect(progressWords({ ...h, age_seconds: 240 }, NOW).age).toBe("checks running for 4m");
    expect(progressWords({ ...h, age_seconds: 11400 }, NOW)).toMatchObject({
      age: "checks running for 3h",
      stale: false,
    });
    expect(progressWords({ ...h, age_seconds: 11460 }, NOW)).toMatchObject({
      age: "checks still running after 3h",
      stale: true,
    });
    expect(progressWords({ ...h, age_seconds: 11760 }, NOW).full).toBe(
      "Build finished · checks still running after 3h",
    );
  });

  it("keeps the handoff minute edges whole", () => {
    const h = { ...REPORT, phase: "handoff" };
    expect(progressWords({ ...h, age_seconds: 59 }, NOW).age).toBe("checks running");
    expect(progressWords({ ...h, age_seconds: 60 }, NOW).age).toBe("checks running for 1m");
    expect(progressWords({ ...h, age_seconds: 11459 }, NOW).stale).toBe(false);
  });

  it("reads any other phase as a build report", () => {
    for (const phase of ["build", "review", "plan", "", "other"]) {
      expect(progressWords({ ...REPORT, phase, age_seconds: 2400 }, NOW).age).toBe(
        "no update for 40m",
      );
    }
    expect(progressWords({ steps: 14, lines: 128, age_seconds: 120 }, NOW).age).toBe("2m ago");
  });

  it("reads no progress when a present phase is not a string", () => {
    expect(progressWords({ ...REPORT, phase: 3 }, NOW).lead).toBe("No progress yet");
  });

  it("reads no progress for a report that is absent, null or not an object", () => {
    const none = { lead: "No progress yet", age: "", stale: false, full: "No progress yet" };
    expect(progressWords(undefined, NOW)).toEqual(none);
    expect(progressWords(null, NOW)).toEqual(none);
    expect(progressWords("Step 14", NOW)).toEqual(none);
    expect(progressWords(14, NOW)).toEqual(none);
    expect(progressWords(true, NOW)).toEqual(none);
    expect(progressWords([14, 128, 126], NOW)).toEqual(none);
  });

  it("reads no progress for a report missing a count or carrying a bad one", () => {
    const none = { lead: "No progress yet", age: "", stale: false, full: "No progress yet" };
    expect(progressWords({}, NOW)).toEqual(none);
    expect(progressWords({ phase: "build", steps: 14, lines: 128 }, NOW)).toEqual(none);
    expect(progressWords({ ...REPORT, steps: "14" }, NOW)).toEqual(none);
    expect(progressWords({ ...REPORT, lines: -1 }, NOW)).toEqual(none);
    expect(progressWords({ ...REPORT, age_seconds: 12.5 }, NOW)).toEqual(none);
  });
});

describe("columnChars", () => {
  it("takes the longest figure and time across every run", () => {
    const runs = [run(12, 60), run(113, 90), run(5, 60)];
    expect(columnChars(runs, NOW)).toEqual({
      figure: "overdue +23m".length,
      time: "113m of 90m".length,
    });
  });

  it("measures runs inside their limit by their percent and time", () => {
    expect(columnChars([run(5, 60), run(41, 90)], NOW)).toEqual({
      figure: 3,
      time: "41m of 90m".length,
    });
  });
});

// The addresses a row can carry that its links must draw as absent: missing, empty, not a string, or
// on another site.
const UNUSABLE: readonly unknown[] = [
  undefined,
  "",
  null,
  42,
  { href: "https://linear.app/acme/issue/DEMO-1" },
  "http://linear.app/acme/issue/DEMO-1",
  "https://linear.app.evil.example/acme/issue/DEMO-1",
  "https://github.com.evil.example/acme/widgets/actions/runs/7",
  "javascript:alert(1)",
];

describe("run links", () => {
  it("reads the Linear issue and the Actions run where each is on its own site", () => {
    const row = {
      ...run(5, 60),
      ticket_url: "https://linear.app/acme/issue/DEMO-1",
      stage_run_url: "https://github.com/acme/widgets/actions/runs/7",
    };
    expect(ticketLink(row)).toBe("https://linear.app/acme/issue/DEMO-1");
    expect(stageRunLink(row)).toBe("https://github.com/acme/widgets/actions/runs/7");
  });

  it("reads each address only on its own site", () => {
    const swapped = {
      ...run(5, 60),
      ticket_url: "https://github.com/acme/widgets/actions/runs/7",
      stage_run_url: "https://linear.app/acme/issue/DEMO-1",
    };
    expect(ticketLink(swapped)).toBeNull();
    expect(stageRunLink(swapped)).toBeNull();
  });

  it("reads an unusable address as no link and keeps the answer valid", () => {
    expect(ticketLink(run(5, 60))).toBeNull();
    expect(stageRunLink(run(5, 60))).toBeNull();
    for (const address of UNUSABLE) {
      const row = { ...run(5, 60), ticket_url: address, stage_run_url: address };
      expect(ticketLink(row)).toBeNull();
      expect(stageRunLink(row)).toBeNull();
      expect(isRunning({ runs: [row, run(6, 60)] })).toBe(true);
    }
  });
});

describe("removedRuns", () => {
  it("reads the runs that left the list, dropping one it cannot name", () => {
    const gone = { ticket: "DEMO-2", repo: "acme/widgets", ended_first: false };
    expect(removedRuns({ removed: [gone, { ticket: 7 }, null] })).toEqual([gone]);
    expect(removedRuns({})).toEqual([]);
  });
});
