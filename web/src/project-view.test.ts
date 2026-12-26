import { describe as suite, expect, it } from "bun:test";
import type { PhaseSnapshot, Project, WaitingTicket } from "./project-list";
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

suite("a project row whose tickets wait on a blocker", () => {
  const row = (id: string, reason: string): WaitingTicket => ({
    id,
    title: "t",
    blocker_id: "FRG-611",
    blocker_title: "b",
    reason,
    stage: "",
    phase: "",
    needs_me: reason === "merge",
  });
  const waiting = [row("FRG-1", "in-progress"), row("FRG-2", "merge")];
  const running = (over: Partial<PhaseSnapshot>) =>
    project({
      snapshot: snapshot({ queued: 4, ...over }),
      queue: { in_flight: 2, held: 0 },
    });
  const moved = [
    { text: "71 of 77 tickets done", keep: false },
    { text: "2 in flight, 4 queued", keep: false, moved: true },
    { text: "2 wait on a blocker; 1 needs you", keep: true },
    { text: "Added 32d ago", keep: false },
  ];

  it("keeps the waiting line and moves the in flight line", () => {
    const view = describe(running({ waiting }), NOW);
    expect(view.lines).toEqual(moved);
    expect(view.waiting.map((w) => w.id)).toEqual(["FRG-2", "FRG-1"]);
  });

  it("is today's row with the list absent, null or empty", () => {
    const today = describe(running({}), NOW);
    expect(today.lines).toEqual([
      { text: "71 of 77 tickets done", keep: false },
      { text: "2 in flight, 4 queued", keep: true },
      { text: "Added 32d ago", keep: false },
    ]);
    for (const none of [null, []]) {
      const view = describe(running({ waiting: none, also_starts: none }), NOW);
      expect({ ...view, readable: today.readable }).toEqual(today);
    }
    expect(today.waiting).toEqual([]);
    expect(today.alsoStarts).toBeNull();
  });

  it("moves the line of a stopped and a stopping project too", () => {
    const paused = (inFlight: number) =>
      describe(
        project({
          paused: true,
          snapshot: snapshot({ waiting }),
          queue: { in_flight: inFlight, held: 3 },
        }),
        NOW,
      ).lines.filter((l) => l.moved);
    expect(paused(0)).toEqual([{ text: "3 queued, held until resumed", keep: false, moved: true }]);
    expect(paused(1)).toEqual([{ text: "1 finishing, 3 queued held", keep: false, moved: true }]);
  });

  it("keeps one line and moves none on an idle project", () => {
    for (const over of [{ waiting }, { waiting, phases: [], current: "" }]) {
      const { lines } = describe(project({ snapshot: snapshot(over) }), NOW);
      expect(lines.filter((l) => l.keep).map((l) => l.text)).toEqual([
        "2 wait on a blocker; 1 needs you",
      ]);
      expect(lines.some((l) => l.moved)).toBe(false);
      expect(lines.at(-1)?.text.toLowerCase()).toContain("added 32d ago");
    }
  });

  it("reads the switch as on unless it is saved off", () => {
    const line = (clear: boolean | null | undefined) =>
      describe(
        project({
          clear_blockers: clear,
          snapshot: snapshot({ waiting: [row("FRG-1", "not-started")] }),
        }),
        NOW,
      ).lines.find((l) => l.keep)?.text;
    expect(line(undefined)).toBe("1 waits on a blocker");
    expect(line(null)).toBe("1 waits on a blocker");
    expect(line(true)).toBe("1 waits on a blocker");
    expect(line(false)).toBe("1 waits on a blocker; 1 needs you");
  });

  it("names what START also starts, unless the switch is off", () => {
    const also = (clear: boolean) =>
      describe(
        project({ clear_blockers: clear, snapshot: snapshot({ also_starts: ["FRG-611"] }) }),
        NOW,
      ).alsoStarts;
    expect(also(true)).toBe("Also starts 1 blocker from outside this phase: FRG-611.");
    expect(also(false)).toBeNull();
  });

  it("reads neither list from a snapshot that could not be read", () => {
    const view = describe(running({ unreadable: true, waiting, also_starts: ["FRG-611"] }), NOW);
    expect(view.waiting).toEqual([]);
    expect(view.alsoStarts).toBeNull();
  });

  it("drops a row it cannot name and words one with no stage or phase", () => {
    const served = [
      null,
      { id: "FRG-1", reason: "merge" },
      { id: "FRG-2", blocker_id: "FRG-3", reason: "running", stage: null },
      { id: "FRG-4", blocker_id: "FRG-5", reason: "queued" },
    ];
    const view = describe(running({ waiting: served, also_starts: {} }), NOW);
    expect(view.waiting.map((w) => w.id)).toEqual(["FRG-2", "FRG-4"]);
    expect(view.alsoStarts).toBeNull();
  });

  it("offers Details while a phase runs, drains or is held, or a ticket waits", () => {
    const idle = project();
    expect(describe(idle, NOW).hasDetails).toBe(false);
    expect(describe(project({ reach: { status: "checking" } }), NOW).hasDetails).toBe(false);
    for (const one of [
      running({}),
      project({ paused: true }),
      project({ paused: true, queue: { in_flight: 1, held: 0 } }),
      project({ snapshot: snapshot({ waiting }) }),
    ]) {
      expect(describe(one, NOW).hasDetails).toBe(true);
    }
  });

  // The button shown and when a blocker nobody started starts, over every state of a project.
  const eligible = snapshot({ eligible: ["FRG-7"] });
  const away = { status: "unreachable", reason: "not-found" };
  const checking = { status: "checking" };
  const inFlight = { in_flight: 1, held: 0 };
  const moving = snapshot({ in_flight: [{ id: "FRG-7", title: "A ticket", stage: "building" }] });
  const held = snapshot({ queued: 1 });
  it.each([
    ["running", project({ snapshot: moving, queue: inFlight }), "STOP", "by itself"],
    ["running outside the phase alone", project({ queue: inFlight }), "STOP", null],
    ["queued", running({}), "STOP", "by itself"],
    ["stopped", project({ paused: true, snapshot: held }), "RESUME", "after RESUME"],
    ["stopped with nothing handed over", project({ paused: true }), "RESUME", null],
    ["stopped, unread", project({ paused: true, snapshot: null }), "RESUME", null],
    ["finishing", project({ paused: true, snapshot: held, queue: inFlight }), "RESUME", null],
    ["idle and startable", project({ snapshot: eligible }), "START", "after START"],
    ["idle with nothing to start", project(), "START", null],
    ["idle and checking", project({ snapshot: eligible, reach: checking }), "START", null],
    ["idle and unreachable", project({ snapshot: eligible, reach: away }), "START", null],
    [
      "running and checking",
      project({ snapshot: moving, queue: inFlight, reach: checking }),
      null,
      null,
    ],
    [
      "running and unreachable",
      project({ snapshot: moving, queue: inFlight, reach: away }),
      "STOP",
      null,
    ],
    [
      "stopped and checking",
      project({ snapshot: held, paused: true, reach: checking }),
      null,
      null,
    ],
    [
      "stopped and unreachable",
      project({ snapshot: held, paused: true, reach: away }),
      "RESUME",
      null,
    ],
    [
      "just asked to start",
      project({ snapshot: eligible, start_requested_at: "2026-11-01T23:00:00Z" }),
      null,
      null,
    ],
  ])("shows a project %s its button and when a blocker starts", (_, one, button, starts) => {
    const view = describe(one, NOW);
    expect({ button: view.button, starts: view.starts }).toEqual({ button, starts });
  });
});
