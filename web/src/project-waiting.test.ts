import { describe, expect, it } from "bun:test";
import type { WaitingTicket } from "./project-list";
import {
  alsoStartsWords,
  idsOf,
  reasonOf,
  waitingFirst,
  waitingLine,
  waitingTickets,
} from "./project-waiting";

function ticket(over: Partial<WaitingTicket> = {}): WaitingTicket {
  return {
    id: "FRG-620",
    title: "The blocked ticket",
    blocker_id: "FRG-611",
    blocker_title: "Install the app on the server",
    reason: "in-progress",
    stage: "",
    phase: "",
    needs_me: false,
    ...over,
  };
}

const mine = (id: string) => ticket({ id, reason: "merge", needs_me: true });
const others = (id: string) => ticket({ id });

describe("waitingLine", () => {
  it.each([
    ["one, not mine", [others("A")], "1 waits on a blocker"],
    ["one, mine", [mine("A")], "1 waits on a blocker; 1 needs you"],
    ["several, none mine", [others("A"), others("B")], "2 wait on a blocker"],
    ["several, one mine", [others("A"), mine("B")], "2 wait on a blocker; 1 needs you"],
    ["all mine", [mine("A"), mine("B"), mine("C"), mine("D")], "4 wait on a blocker; 4 need you"],
  ])("counts %s", (_, rows, words) => {
    expect(waitingLine(rows, true)).toBe(words);
  });

  it("is absent with nothing waiting", () => {
    expect(waitingLine([], true)).toBeNull();
  });

  it("counts a ticket not started as mine only while the switch is off", () => {
    const rows = [ticket({ reason: "not-started" })];
    expect(waitingLine(rows, true)).toBe("1 waits on a blocker");
    expect(waitingLine(rows, false)).toBe("1 waits on a blocker; 1 needs you");
  });
});

describe("reasonOf", () => {
  it.each([
    [{ reason: "running", stage: "building" }, "is building."],
    [{ reason: "running", stage: "planning" }, "is planning."],
    [{ reason: "running", stage: "" }, "is building."],
    [{ reason: "running", stage: "review" }, "is building."],
    [{ reason: "queued", phase: "Phase 5 - Tuning" }, "is queued to start, from Phase 5 - Tuning."],
    [{ reason: "queued", phase: "" }, "is queued to start. It is in no phase."],
    [{ reason: "merging" }, "is merging by itself."],
    [{ reason: "in-progress" }, "is in progress."],
    [{ reason: "unknown" }, "is still open."],
    [{ reason: "a-later-reason" }, "is still open."],
    [{ reason: "toString" }, "is still open."],
  ])("words %j as nothing for me to do", (over, words) => {
    expect(reasonOf(ticket(over), true, "by itself")).toEqual({ mine: false, words });
  });

  it.each([
    ["by itself" as const, "has not started yet. It starts by itself."],
    ["after RESUME" as const, "has not started yet. It starts after RESUME."],
    ["after START" as const, "has not started yet. It starts after START."],
    [null, "has not started yet."],
  ])("words a blocker not started that starts %s, never as my step", (starts, words) => {
    const row = ticket({ reason: "not-started" });
    expect(reasonOf(row, true, starts)).toEqual({ mine: false, words });
    expect(reasonOf(row, false, starts).words).toStartWith("delegate it to Forge Wingman");
  });

  it.each([
    ["merge", "merge its pull request, in Actions on Overview."],
    ["draft", "its pull request is a draft. Finish it, then merge it."],
    ["merged", "it is merged. Do the check its ticket still lists, then mark it Done in Linear."],
    ["stopped", "its run stopped. Retry it, in Actions on Overview."],
    ["decision", "it is waiting for your answer, in Actions on Overview."],
    ["held", "remove its hold label in Linear."],
    ["by-hand", "Install the app on the server"],
    ["other-project", "it is in another project. Start it there."],
  ])("words %s as my step", (reason, words) => {
    expect(reasonOf(ticket({ reason, needs_me: true }), true, "by itself")).toEqual({
      mine: true,
      words,
    });
  });

  it.each([[""], ["FRG-611"]])("still names a step when the blocker's title is %j", (title) => {
    const untitled = ticket({ reason: "by-hand", blocker_id: "FRG-611", blocker_title: title });
    expect(reasonOf(untitled, true, null)).toEqual({
      mine: true,
      words: "open it in Linear and do it by hand.",
    });
  });

  it.each([
    ["merged", "it is merged. Mark it Done in Linear."],
    [
      "not-started",
      "delegate it to Forge Wingman in Linear, or turn on Clear blockers automatically in Configuration.",
    ],
  ])("words %s as my step with the switch off", (reason, words) => {
    expect(reasonOf(ticket({ reason, needs_me: true }), false, "by itself")).toEqual({
      mine: true,
      words,
    });
  });
});

describe("a reason this version does not know", () => {
  it("is mine when the server says so, and a known one never is by that alone", () => {
    const later = ticket({ reason: "a-later-reason", needs_me: true });
    expect(reasonOf(later, true, "by itself")).toEqual({ mine: true, words: "it is still open." });
    expect(waitingLine([later], true)).toBe("1 waits on a blocker; 1 needs you");
    expect(reasonOf(ticket({ reason: "merging", needs_me: true }), true, "by itself").mine).toBe(
      false,
    );
  });
});

describe("waitingTickets", () => {
  it("keeps a whole row as served", () => {
    expect(waitingTickets([ticket()])).toEqual([ticket()]);
  });

  it.each([[undefined], [null], [{}], [{ length: 1 }], ["FRG-620"], [3]])(
    "reads %j as nothing waiting",
    (served) => {
      expect(waitingTickets(served)).toEqual([]);
    },
  );

  it("drops a row that is no object or names no ticket or no blocker", () => {
    const { id: _, ...noId } = ticket();
    const { blocker_id: __, ...noBlocker } = ticket();
    const rows = [null, "x", noId, noBlocker, ticket({ id: "" }), { ...ticket(), blocker_id: 7 }];
    expect(waitingTickets([...rows, ticket({ id: "FRG-9" })]).map((row) => row.id)).toEqual([
      "FRG-9",
    ]);
  });

  it.each([[undefined], [null], [7]])("reads any other field served as %j as empty", (none) => {
    const bare = { id: "FRG-1", blocker_id: "FRG-2" };
    const served = {
      ...bare,
      title: none,
      blocker_title: none,
      reason: none,
      stage: none,
      phase: none,
      needs_me: none,
    };
    const empty = { title: "", blocker_title: "", reason: "", stage: "", phase: "" };
    expect(waitingTickets([served])).toEqual([{ ...bare, ...empty, needs_me: false }]);
  });
});

describe("idsOf", () => {
  it("keeps the ids of a list and reads anything else as none", () => {
    expect(idsOf(["FRG-1", null, 3, "", "FRG-2"])).toEqual(["FRG-1", "FRG-2"]);
    for (const served of [undefined, null, {}, "FRG-1"]) {
      expect(idsOf(served)).toEqual([]);
    }
  });
});

describe("waitingFirst", () => {
  it("puts those that need me first, each group in the order served", () => {
    const rows = [others("A"), mine("B"), others("C"), mine("D")];
    expect(waitingFirst(rows, true).map((row) => row.id)).toEqual(["B", "D", "A", "C"]);
    expect(rows.map((row) => row.id)).toEqual(["A", "B", "C", "D"]);
  });
});

describe("alsoStartsWords", () => {
  const FIVE = ["FRG-611", "FRG-612", "FRG-618", "FRG-619", "FRG-620"];
  it.each([
    [0, null],
    [1, "Also starts 1 blocker from outside this phase: FRG-611."],
    [2, "Also starts 2 blockers from outside this phase: FRG-611 and FRG-612."],
    [3, "Also starts 3 blockers from outside this phase: FRG-611, FRG-612 and FRG-618."],
    [4, "Also starts 4 blockers from outside this phase: FRG-611, FRG-612, FRG-618 and 1 more."],
    [5, "Also starts 5 blockers from outside this phase: FRG-611, FRG-612, FRG-618 and 2 more."],
  ])("names %i", (count, words) => {
    expect(alsoStartsWords(FIVE.slice(0, count))).toBe(words);
  });
});
