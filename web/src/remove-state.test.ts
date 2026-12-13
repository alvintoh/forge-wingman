import { afterEach, describe, expect, it, mock } from "bun:test";
import type { PhaseSnapshot, Project } from "./project-list";
import {
  type RemovalStatus,
  removalWords,
  removeProject,
  settleRemoval,
  shownProjects,
  listedAfterRemoval,
} from "./remove-state";

function snapshot(over: Partial<PhaseSnapshot> = {}): PhaseSnapshot {
  return {
    phases: [{ name: "Phase 1", done: 2, total: 6 }],
    current: "Phase 1",
    in_flight: [],
    queued: 0,
    queued_blocked: 0,
    eligible: [],
    eligible_blocked: 0,
    unreadable: false,
    reason: "",
    at: "2026-12-13T00:00:00Z",
    ...over,
  };
}

function project(over: Partial<Project> = {}): Project {
  return {
    repository: "alvintoh/forge-octant",
    linear_project: "Forge Octant",
    added_at: "2026-10-01T00:00:00Z",
    paused: false,
    reach: { status: "reachable" },
    snapshot: snapshot(),
    queue: { in_flight: 0, held: 0 },
    ...over,
  };
}

describe("removalWords", () => {
  it("tells a finished project it can be added again", () => {
    expect(removalWords(project())).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are. You can add it again later.",
    );
  });

  it("tells a running project its runs in flight finish and its queued tickets wait", () => {
    const running = project({ queue: { in_flight: 2, held: 4 } });
    expect(removalWords(running)).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. The 2 runs in flight finish; its 4 queued tickets wait until you add it again, and then run. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.",
    );
  });

  it("tells a stopped project its held tickets wait and adding it back does not keep it stopped", () => {
    const stopped = project({ paused: true, queue: { in_flight: 0, held: 3 } });
    expect(removalWords(stopped)).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. Its 3 queued tickets wait until you add it again, and then run: adding it back does not keep it stopped. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.",
    );
  });

  it("counts a running project's queued runs even while its phases cannot be read", () => {
    const running = project({
      queue: { in_flight: 1, held: 2 },
      snapshot: snapshot({ unreadable: true }),
    });
    expect(removalWords(running)).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. The 1 run in flight finishes; its 2 queued tickets wait until you add it again, and then run. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.",
    );
  });

  it("says one queued ticket in the singular", () => {
    expect(removalWords(project({ queue: { in_flight: 0, held: 1 } }))).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. Its 1 queued ticket waits until you add it again, and then runs. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.",
    );
  });

  it("counts one run and no queue in the singular", () => {
    expect(removalWords(project({ queue: { in_flight: 1, held: 0 } }))).toBe(
      "It leaves this list and the dispatcher stops taking its tickets. The 1 run in flight finishes. Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.",
    );
  });
});

describe("removeProject", () => {
  const realFetch = globalThis.fetch;
  const realError = console.error;
  afterEach(() => {
    globalThis.fetch = realFetch;
    console.error = realError;
  });

  // answer fakes the surface: it records each request and answers with status, or throws.
  function answer(status: number | "throw") {
    const calls: { path: string; init: RequestInit | undefined }[] = [];
    globalThis.fetch = Object.assign(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        calls.push({ path: String(input), init });
        if (status === "throw") {
          throw new TypeError("Failed to fetch");
        }
        return new Response(null, { status });
      },
      { preconnect: realFetch.preconnect },
    );
    console.error = mock(() => {});
    return calls;
  }

  function steps(current = true) {
    const statuses: RemovalStatus[] = [];
    const close = mock(() => {});
    const removed = mock((_stillOpen: boolean) => {});
    return {
      statuses,
      close,
      removed,
      steps: {
        setStatus: (s: RemovalStatus) => statuses.push(s),
        current: () => current,
        close,
        removed,
      },
    };
  }

  it("posts the repository to the remove endpoint, then closes and reports the removal", async () => {
    const calls = answer(202);
    const s = steps();
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(calls).toHaveLength(1);
    expect(calls[0]?.path).toBe("/api/projects/remove");
    expect(calls[0]?.init?.method).toBe("POST");
    expect(calls[0]?.init?.body).toBe('{"repository":"alvintoh/forge-octant"}');
    expect(s.statuses).toEqual(["removing"]);
    expect(s.close).toHaveBeenCalledTimes(1);
    expect(s.removed).toHaveBeenCalledWith(true);
  });

  it("reports a removal made after the confirm was closed as made with it shut", async () => {
    answer(202);
    const s = steps(false);
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(s.removed).toHaveBeenCalledWith(false);
  });

  it("treats a project no longer listed as removed", async () => {
    answer(404);
    const s = steps();
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(s.removed).toHaveBeenCalledTimes(1);
  });

  it("keeps the confirm open and says the removal was not made when the surface refuses it", async () => {
    answer(500);
    const s = steps();
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(s.statuses).toEqual(["removing", "failed"]);
    expect(s.close).not.toHaveBeenCalled();
    expect(s.removed).not.toHaveBeenCalled();
  });

  it("says the removal was not made when the request never reaches the surface", async () => {
    answer("throw");
    const s = steps();
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(s.statuses).toEqual(["removing", "failed"]);
    expect(s.close).not.toHaveBeenCalled();
  });

  it("shows no refusal in a confirm closed while the removal was out", async () => {
    answer(500);
    const s = steps(false);
    await removeProject("alvintoh/forge-octant", s.steps);
    expect(s.statuses).toEqual(["removing"]);
  });
});

describe("shownProjects", () => {
  const list = [project({ repository: "alvintoh/a" }), project({ repository: "alvintoh/b" })];

  it("leaves a removed project out of the read it was removed from", () => {
    const shown = shownProjects(list, { repository: "alvintoh/a", readAt: 5 }, 5);
    expect(shown.map((p) => p.repository)).toEqual(["alvintoh/b"]);
  });

  it("shows a newer read as it is, so a project added back is listed", () => {
    expect(shownProjects(list, { repository: "alvintoh/a", readAt: 5 }, 6)).toBe(list);
    expect(shownProjects(list, null, 5)).toBe(list);
  });
});

describe("listedAfterRemoval", () => {
  const list = [project({ repository: "alvintoh/a" }), project({ repository: "alvintoh/b" })];
  const read = { projects: list, total: 2, readAt: 5 };

  it("drops a removed project from the list and from the count", () => {
    const listed = listedAfterRemoval(read, { repository: "alvintoh/a", readAt: 5 });
    expect(listed.projects.map((p) => p.repository)).toEqual(["alvintoh/b"]);
    expect(listed.total).toBe(1);
  });

  it("lists the read as it is while nothing is hidden", () => {
    expect(listedAfterRemoval(read, null)).toEqual({ projects: list, total: 2 });
  });
});

describe("settleRemoval", () => {
  const latest = {
    projects: [
      project({ repository: "alvintoh/forge-octant" }),
      project({ repository: "alvintoh/x" }),
    ],
    readAt: 9,
  };

  it("hides the project from the latest read and says it was removed by its own name", () => {
    expect(settleRemoval("alvintoh/forge-octant", latest, true)).toEqual({
      removal: { repository: "alvintoh/forge-octant", readAt: 9 },
      words: "forge-octant was removed.",
      focusHeading: true,
    });
  });

  it("leaves focus where it is when the confirm was closed first", () => {
    expect(settleRemoval("alvintoh/forge-octant", latest, false).focusHeading).toBe(false);
  });
});
