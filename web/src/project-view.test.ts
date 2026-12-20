import { describe as suite, expect, it } from "bun:test";
import type { PhaseSnapshot, Project } from "./project-list";
import { NOTHING_TO_START, describe } from "./project-view";

const NOW = Date.parse("2026-11-02T00:00:00Z");

function snapshot(over: Partial<PhaseSnapshot> = {}): PhaseSnapshot {
  return {
    phases: [{ name: "Phase 4", done: 71, total: 77 }],
    current: "Phase 4",
    in_flight: [],
    queued: 0,
    queued_blocked: 0,
    eligible: [],
    eligible_blocked: 0,
    unreadable: false,
    reason: "",
    at: "2026-11-01T23:00:00Z",
    ...over,
  };
}

function project(over: Partial<Project> = {}): Project {
  return {
    repository: "alvintoh/forge-wingman",
    linear_project: "Forge Wingman",
    added_at: "2026-10-01T00:00:00Z",
    paused: false,
    reach: { status: "reachable" },
    snapshot: snapshot(),
    queue: { in_flight: 0, held: 0 },
    ...over,
  };
}

suite("a project row whose phase has nothing to start", () => {
  it("shows START disabled, with the drawn reason", () => {
    const view = describe(project(), NOW);
    expect(view.startDisabled).toBe(true);
    expect(view.startable).toBe(false);
    expect(view.notice).toBe(
      "Cannot start as no ticket in this phase is ready to delegate. Please resolve them to start.",
    );
    expect(view.notice).toBe(NOTHING_TO_START);
  });

  it("is startable, with no notice, when a ticket is eligible", () => {
    const view = describe(project({ snapshot: snapshot({ eligible: ["FRG-1"] }) }), NOW);
    expect(view.startable).toBe(true);
    expect(view.startDisabled).toBe(false);
    expect(view.notice).toBeNull();
  });

  it("is unchanged while paused, running, queued or held", () => {
    for (const p of [
      project({ paused: true }),
      project({ queue: { in_flight: 1, held: 0 } }),
      project({ snapshot: snapshot({ queued: 2 }) }),
      project({ queue: { in_flight: 0, held: 1 } }),
      project({ snapshot: snapshot({ in_flight: [{ id: "FRG-2", title: "t", stage: "build" }] }) }),
    ]) {
      const view = describe(p, NOW);
      expect(view.startDisabled).toBe(false);
      expect(view.notice).toBeNull();
    }
  });

  it("is unchanged while checking, unreachable, unread, unreadable or without phases", () => {
    for (const p of [
      project({ reach: { status: "checking" } }),
      project({ reach: { status: "unreachable", reason: "not-found" } }),
      project({ snapshot: null }),
      project({ snapshot: snapshot({ unreadable: true }) }),
      project({ snapshot: snapshot({ phases: [], current: "" }) }),
    ]) {
      expect(describe(p, NOW).notice).not.toBe(NOTHING_TO_START);
    }
  });

  it("lets a pending start or a recorded refusal win the notice", () => {
    const pending = describe(project({ start_requested_at: "2026-11-02T00:00:00Z" }), NOW);
    expect(pending.notice).toBe("Start requested, delegates on the next poll.");
    const refused = describe(project({ start_refusal: "no-eligible-ticket" }), NOW);
    expect(refused.notice).toBe(
      "The last start was not carried out: no ticket was ready to start.",
    );
  });
});

suite("a project whose phases are all done", () => {
  const done = snapshot({
    phases: [
      { name: "Phase 1", done: 5, total: 5 },
      { name: "Phase 2", done: 6, total: 6 },
      { name: "Phase 3", done: 4, total: 4 },
      { name: "Phase 4", done: 9, total: 9 },
    ],
    current: "",
  });
  const lastActivity = "2026-10-31T00:00:00Z";

  it("reads its phase count and when it was last active, on one kept line", () => {
    const view = describe(project({ snapshot: done, last_activity: lastActivity }), NOW, {
      doneLine: true,
    });
    expect(view.lines).toEqual([
      {
        text: "All 4 phases done; active 2d ago",
        keep: true,
        parts: ["All 4 phases done", "active 2d ago"],
      },
    ]);
  });

  it("says one phase in the singular", () => {
    const one = snapshot({ phases: [{ name: "Phase 1", done: 3, total: 3 }], current: "" });
    const view = describe(project({ snapshot: one, last_activity: lastActivity }), NOW, {
      doneLine: true,
    });
    expect(view.lines[0]?.text).toBe("All 1 phase done; active 2d ago");
  });

  it("keeps its moving and held lines while a run is in flight or it is stopped", () => {
    const running = describe(project({ snapshot: done, queue: { in_flight: 1, held: 0 } }), NOW, {
      doneLine: true,
    });
    expect(running.lines.map((l) => l.text)).toContain("1 in flight, 0 queued");
    const stopped = describe(
      project({ snapshot: done, paused: true, queue: { in_flight: 0, held: 2 } }),
      NOW,
      { doneLine: true },
    );
    expect(stopped.lines.map((l) => l.text)).toContain("2 queued, held until resumed");
  });

  it("reads as before where a screen does not ask for the line, as the Overview does not", () => {
    const at = { last_activity: lastActivity };
    expect(describe(project({ snapshot: done, ...at }), NOW).lines).toEqual([
      { text: "Active 2d ago", keep: true },
    ]);
    const noPhase = snapshot({ phases: [], current: "" });
    expect(describe(project({ snapshot: noPhase, ...at }), NOW).lines).toEqual([
      { text: "No phases yet; active 2d ago", keep: true },
    ]);
    const unreadable = { ...done, unreadable: true };
    expect(
      describe(project({ snapshot: unreadable, ...at }), NOW, { doneLine: true }).lines,
    ).toEqual([{ text: "Active 2d ago", keep: true }]);
  });
});

suite("a project the dispatcher cannot read", () => {
  const checkedAt = new Date(NOW - 6 * 60_000).toISOString();

  it("names it, says a refresh checks again, and says when it was last checked", () => {
    for (const reason of ["forbidden", "unauthorized"]) {
      const p = project({
        repository: "alvintoh/parallax",
        reach: { status: "unreachable", reason, checked_at: checkedAt },
      });
      expect(describe(p, NOW, { name: "parallax" }).notice).toBe(
        "Forge Wingman's GitHub App cannot read parallax. Check it is installed on the repository, then refresh to check again. Last checked 6m ago.",
      );
    }
  });

  it("leaves out the last check when none is recorded", () => {
    const p = project({ reach: { status: "unreachable", reason: "forbidden" } });
    expect(describe(p, NOW, { name: "forge-wingman" }).notice).toBe(
      "Forge Wingman's GitHub App cannot read forge-wingman. Check it is installed on the repository, then refresh to check again.",
    );
  });

  it("names the repository and the app where it is not found", () => {
    const p = project({ reach: { status: "unreachable", reason: "not-found" } });
    expect(describe(p, NOW).notice).toBe(
      "alvintoh/forge-wingman was not found, or Forge Wingman's GitHub App cannot see it. Check its name and access on GitHub to start a phase.",
    );
  });
});
