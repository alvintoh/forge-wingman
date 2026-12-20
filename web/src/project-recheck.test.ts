import { describe, expect, it } from "bun:test";
import type { Project, ProjectsState } from "./project-list";
import {
  RECHECK_CAP_MS,
  type Recheck,
  capLeft,
  checkingView,
  recheckAnswered,
  recheckFor,
  recheckWakeAt,
} from "./project-recheck";

const PRESSED = Date.parse("2026-12-20T00:00:00Z");
const WAKE_AT = "2026-12-20T00:00:01Z";

function project(repository: string, reach: Project["reach"]): Project {
  return {
    repository,
    linear_project: "Forge Wingman",
    added_at: "2026-10-01T00:00:00Z",
    paused: false,
    reach,
    snapshot: null,
    queue: { in_flight: 0, held: 0 },
  };
}

const reachable = project("alvintoh/forge-wingman", { status: "reachable" });
const forbidden = project("alvintoh/parallax", {
  status: "unreachable",
  reason: "forbidden",
  checked_at: "2026-12-19T23:54:00Z",
});

function waiting(over: Partial<Recheck> = {}): Recheck {
  return { repositories: [forbidden.repository], wakeAt: WAKE_AT, startedAt: PRESSED, ...over };
}

describe("recheckFor", () => {
  it("covers each project that is not reachable", () => {
    expect(recheckFor([reachable, forbidden], null, PRESSED)).toEqual({
      repositories: ["alvintoh/parallax"],
      wakeAt: "",
      startedAt: PRESSED,
    });
  });

  it("asks nothing when every project is reachable", () => {
    expect(recheckFor([reachable], null, PRESSED)).toBeNull();
  });

  it("asks nothing while a recheck is in flight", () => {
    expect(recheckFor([forbidden], waiting(), PRESSED)).toBeNull();
  });
});

describe("recheckWakeAt", () => {
  it("waits for the wake the dispatcher was woken by, or one already pending", () => {
    expect(recheckWakeAt(true, { woke: true, wake_at: WAKE_AT })).toBe(WAKE_AT);
    expect(recheckWakeAt(true, { woke: false, pending: true, wake_at: WAKE_AT })).toBe(WAKE_AT);
  });

  it("ends the wait when nothing was woken", () => {
    expect(recheckWakeAt(true, { woke: false, wake_at: WAKE_AT })).toBeNull();
  });

  it("ends the wait on a 502 or a 503", () => {
    expect(recheckWakeAt(false, { woke: true, wake_at: WAKE_AT })).toBeNull();
  });

  it("ends the wait on an answer with no wake time", () => {
    expect(recheckWakeAt(true, { woke: true })).toBeNull();
  });
});

describe("recheckAnswered", () => {
  const checkedAfter = project(forbidden.repository, {
    ...forbidden.reach,
    checked_at: "2026-12-20T00:00:02Z",
  });
  const checkedAtWake = project(forbidden.repository, { ...forbidden.reach, checked_at: WAKE_AT });

  it("is answered once every covered project was checked after the wake", () => {
    expect(recheckAnswered([reachable, checkedAfter], waiting())).toBe(true);
  });

  it("waits while a covered project was last checked at or before the wake", () => {
    expect(recheckAnswered([forbidden], waiting())).toBe(false);
    expect(recheckAnswered([checkedAtWake], waiting())).toBe(false);
  });

  it("waits while the recheck request is still open", () => {
    expect(recheckAnswered([reachable], waiting({ wakeAt: "" }))).toBe(false);
  });

  it("is answered for a covered project that is no longer listed", () => {
    expect(recheckAnswered([reachable], waiting())).toBe(true);
  });
});

describe("capLeft", () => {
  it("lets a recheck wait five minutes from the press, and no longer", () => {
    expect(capLeft(waiting(), PRESSED + RECHECK_CAP_MS - 1)).toBe(1);
    expect(capLeft(waiting(), PRESSED + 5 * 60_000)).toBe(0);
    expect(capLeft(waiting(), PRESSED + 6 * 60_000)).toBe(0);
  });
});

describe("checkingView", () => {
  const state: ProjectsState = {
    status: "ready",
    total: 2,
    projects: [reachable, forbidden],
    readAt: PRESSED,
    stale: false,
  };

  it("draws each covered project as checking and leaves the rest", () => {
    const view = checkingView(state, waiting());
    expect(view.projects.map((p) => p.reach.status)).toEqual(["reachable", "checking"]);
  });

  it("draws the read as it is once no recheck is in flight", () => {
    expect(checkingView(state, null)).toBe(state);
  });
});
