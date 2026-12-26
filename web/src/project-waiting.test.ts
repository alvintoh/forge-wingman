import { describe, expect, it } from "bun:test";
import type { WaitingTicket } from "./project-list";
import { alsoStartsWords, reasonOf, waitingFirst, waitingLine } from "./project-waiting";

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
    [{ reason: "not-started" }, "has not started yet. It starts by itself."],
    [{ reason: "unknown" }, "is still open."],
    [{ reason: "a-later-reason" }, "is still open."],
    [{ reason: "toString" }, "is still open."],
  ])("words %j as nothing for me to do", (over, words) => {
    expect(reasonOf(ticket(over), true)).toEqual({ mine: false, words });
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
    expect(reasonOf(ticket({ reason, needs_me: true }), true)).toEqual({ mine: true, words });
  });

  it.each([
    ["merged", "it is merged. Mark it Done in Linear."],
    [
      "not-started",
      "delegate it to Forge Wingman in Linear, or turn on Clear blockers automatically in Configuration.",
    ],
  ])("words %s as my step with the switch off", (reason, words) => {
    expect(reasonOf(ticket({ reason, needs_me: true }), false)).toEqual({ mine: true, words });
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
