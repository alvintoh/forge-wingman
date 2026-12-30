import { describe, expect, test } from "bun:test";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { isAutonomy, isRewrite } from "./autonomy/guard";
import { isModelChoiceView } from "./config/model-choice";
import { isRunsAtOnceView } from "./config/runs-at-once";
import { isConfigView, isPeakView, isPollIntervalView, isRunsPerRepoView } from "./config/types";
import { isInbox } from "./inbox/run";
import { isPlansView } from "./plans/view";
import { isGitHubMinutes } from "./running/minutes";
import { isRunning } from "./running/run";
import { isConcurrency } from "./stats/concurrency";
import { isNoTouch } from "./stats/no-touch";
import { isStatsAutonomy } from "./stats/rewrite-line";
import { isRunSuccess } from "./stats/run-success";

const FIXTURES = join(import.meta.dir, "../fixtures");

describe("the committed fixtures", () => {
  // The screenshot tool (tools/shots) answers each read from these files. The test
  // is here, not beside the tool, because only web's tests run in CI.
  // Every /api route the app reads must have one fixture file, and every /api
  // call site must be one the scan can classify: a read helper or a write
  // helper. A literal under any other call is an unclassified route, which the
  // tool would not catch before the shot.
  test("answer every API read and classify every API call", () => {
    const reads = new Set<string>();
    const writes = new Set<string>();
    const unknown: string[] = [];
    for (const file of readdirSync(import.meta.dir, { recursive: true })) {
      const path = join(import.meta.dir, String(file));
      // A test names routes in its assertions, which are no call the app makes.
      if (!/\.tsx?$/.test(path) || /\.test\.tsx?$/.test(path)) {
        continue;
      }
      const source = readFileSync(path, "utf8");
      for (const match of source.matchAll(/(\w+)\s*\(\s*["'`](\/api\/[^"'`$?]*)/g)) {
        const callee = match[1];
        const route = match[2];
        if (callee === undefined || route === undefined) {
          continue;
        }
        if (callee === "fetch" || callee === "useRead" || callee === "scopedUrl") {
          reads.add(route);
        } else if (callee === "postJSON" || callee === "post") {
          writes.add(route);
        } else {
          unknown.push(`${callee}(${route})`);
        }
      }
    }
    expect(unknown).toEqual([]);
    // A write is a route the fixture API refuses, so the scan must see them.
    expect([...writes]).toContain("/api/auto-merge");
    const present = readdirSync(FIXTURES);
    const missing = [...reads].filter(
      (route) => !present.includes(`${route.slice("/api/".length).replaceAll("/", "-")}.json`),
    );
    expect(missing).toEqual([]);
  });
});

// The app checks each endpoint's answer with a guard before it draws it, so a
// fixture the guard rejects would show the page's error state instead. These are
// the exported guards; an unexported one is covered by the page-error failure the
// tool reports.
describe("the fixtures' shapes", () => {
  const fixture = (name: string) =>
    JSON.parse(readFileSync(join(FIXTURES, `${name}.json`), "utf8"));

  test("autonomy passes the page's auto-merge and rewrite guards", () => {
    const autonomy = fixture("autonomy");
    expect(isAutonomy(autonomy)).toBe(true);
    expect(isRewrite(autonomy.rewrite)).toBe(true);
  });

  test("the Configuration page's reads pass their guards", () => {
    expect(isModelChoiceView(fixture("model-choice"))).toBe(true);
    expect(isConfigView(fixture("config"))).toBe(true);
    expect(isPeakView(fixture("peak"))).toBe(true);
    expect(isRunsPerRepoView(fixture("runs-per-repo"))).toBe(true);
    expect(isRunsAtOnceView(fixture("runs-at-once"))).toBe(true);
    expect(isPollIntervalView(fixture("poll-interval"))).toBe(true);
  });

  test("inbox passes its guard", () => {
    expect(isInbox(fixture("inbox"))).toBe(true);
  });

  test("github-minutes passes its guard", () => {
    expect(isGitHubMinutes(fixture("github-minutes"))).toBe(true);
  });

  test("running passes its guard", () => {
    expect(isRunning(fixture("running"))).toBe(true);
  });

  test("running rejects a run without a limit", () => {
    const body = fixture("running") as { runs: Record<string, unknown>[] };
    const { limit_minutes: _limit, ...run } = body.runs[0];
    expect(isRunning({ runs: [run] })).toBe(false);
  });

  test("running rejects a run whose claim time does not parse", () => {
    const body = fixture("running") as { runs: Record<string, unknown>[] };
    expect(isRunning({ runs: [{ ...body.runs[0], claimed_at: "garbage" }] })).toBe(false);
  });

  test("run success passes its guard", () => {
    expect(isRunSuccess(fixture("run-success"))).toBe(true);
  });

  test("no-touch passes its guard", () => {
    expect(isNoTouch(fixture("no-touch"))).toBe(true);
  });

  // The project-scoped reads: acme/widgets carries a project's own figures, acme/gadgets none yet.
  test.each(["acme-widgets", "acme-gadgets"])("the %s reads pass their guards", (repo) => {
    expect(isRunSuccess(fixture(`run-success@${repo}`))).toBe(true);
    expect(isNoTouch(fixture(`no-touch@${repo}`))).toBe(true);
    const autonomy = fixture(`autonomy@${repo}`);
    expect(isStatsAutonomy(autonomy)).toBe(true);
    expect(autonomy.repo_rate).toBeDefined();
    expect(isRewrite(autonomy.rewrite)).toBe(true);
    expect(Array.isArray(fixture(`run-history@${repo}`).runs)).toBe(true);
  });

  test("concurrency passes its guard", () => {
    expect(isConcurrency(fixture("concurrency"))).toBe(true);
  });

  test("plans passes its guard and lists all three stages' requests", () => {
    const plans = fixture("plans");
    expect(isPlansView(plans)).toBe(true);
    expect(plans.shapes.map((s: { shape: unknown }) => s.shape === null)).toEqual([
      false,
      false,
      false,
    ]);
  });
});
