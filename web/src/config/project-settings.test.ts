import { afterEach, beforeEach, describe, expect, it, mock, spyOn } from "bun:test";
import type { Project } from "../project-list";
import {
  NO_ANSWERS,
  changesOf,
  answeredSwitches,
  saveProjectSettings,
  settingsWords,
  shownSwitches,
  withAnswer,
  withFlipped,
  withHeld,
} from "./project-settings";
import type { SettingsStatus } from "./project-settings";

const WIDGETS: Project = {
  repository: "acme/widgets",
  linear_project: "Widgets",
  added_at: "2026-01-20T10:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
  auto_merge: true,
  front_end: true,
  clear_blockers: true,
};
const GADGETS: Project = {
  ...WIDGETS,
  repository: "acme/gadgets",
  auto_merge: false,
  front_end: false,
};
const SAVED = {
  repository: "acme/widgets",
  name: "widgets",
  auto_merge: true,
  front_end: true,
  clear_blockers: true,
};

describe("the chosen settings of one project", () => {
  it("shows what was chosen over what is saved, and drops a switch flipped back", () => {
    const off = withFlipped(SAVED, {}, "auto_merge");
    expect(shownSwitches(SAVED, off)).toEqual({ ...SAVED, auto_merge: false });
    expect(changesOf(SAVED, off)).toEqual({ auto_merge: false });
    const back = withFlipped(SAVED, off, "auto_merge");
    expect(changesOf(SAVED, back)).toEqual({});
  });

  it("counts a choice the list now holds as saved, and keeps the other", () => {
    const chosen = withFlipped(SAVED, withFlipped(SAVED, {}, "auto_merge"), "clear_blockers");
    const reread = { ...SAVED, clear_blockers: false };
    expect(changesOf(reread, chosen)).toEqual({ auto_merge: false });
    expect(shownSwitches(reread, chosen)).toMatchObject({
      auto_merge: false,
      clear_blockers: false,
    });
  });

  it.each([
    ["idle", false, "No changes to save."],
    ["idle", true, "Change not saved yet."],
    ["saving", true, "Saving…"],
    ["failed", true, "Not saved. Try again."],
    // A save whose reply was lost was made after all, as the list read again says.
    ["failed", false, "No changes to save."],
  ] as const)("words %s with changed %p", (status, changed, words) => {
    expect(settingsWords(status, changed)).toBe(words);
  });
});

describe("the switches the page holds", () => {
  const list = [WIDGETS, GADGETS];
  const answer = {
    repository: "acme/widgets",
    auto_merge: false,
    front_end: false,
    clear_blockers: true,
  };

  it("lists each project as read until a save answers for one of them", () => {
    expect(answeredSwitches(list, NO_ANSWERS).map((project) => project.auto_merge)).toEqual([
      true,
      false,
    ]);
    const held = withAnswer(NO_ANSWERS, list, "acme/widgets", answer);
    expect(answeredSwitches(list, held)).toMatchObject([
      { name: "widgets", auto_merge: false, front_end: false, clear_blockers: true },
      { name: "gadgets", auto_merge: false, front_end: false, clear_blockers: true },
    ]);
  });

  it("drops the answers once the list is read again, which is the newer word", () => {
    const held = withAnswer(NO_ANSWERS, list, "acme/widgets", answer);
    const reread = [...list];
    expect(answeredSwitches(reread, held)[0]?.auto_merge).toBe(true);
    const next = withAnswer(held, reread, "acme/gadgets", {
      ...answer,
      repository: "acme/gadgets",
    });
    expect(answeredSwitches(reread, next)[0]?.auto_merge).toBe(true);
  });

  it("keeps the answers for other projects of the same read", () => {
    const one = withAnswer(NO_ANSWERS, list, "acme/widgets", answer);
    const both = withAnswer(one, list, "acme/gadgets", { ...answer, auto_merge: true });
    expect(answeredSwitches(list, both).map((project) => project.auto_merge)).toEqual([
      false,
      true,
    ]);
  });

  it("keeps the auto-merge and front-end choices it has when an answer could not read them", () => {
    const unread = { ...answer, auto_merge: null, front_end: null, clear_blockers: false };
    const first = withAnswer(NO_ANSWERS, list, "acme/widgets", unread);
    expect(answeredSwitches(list, first)[0]).toMatchObject({
      auto_merge: true,
      front_end: true,
      clear_blockers: false,
    });
    const off = withAnswer(NO_ANSWERS, list, "acme/widgets", answer);
    const second = withAnswer(off, list, "acme/widgets", unread);
    expect(answeredSwitches(list, second)[0]).toMatchObject({
      auto_merge: false,
      front_end: false,
    });
  });

  it("holds an open project the list has dropped, and takes the list's own while it has it", () => {
    expect(withHeld(list, null)).toBe(list);
    expect(withHeld(list, { ...WIDGETS, auto_merge: false })).toBe(list);
    expect(withHeld([GADGETS], WIDGETS)).toEqual([GADGETS, WIDGETS]);
  });
});

describe("saveProjectSettings", () => {
  const realFetch = globalThis.fetch;
  let errors: ReturnType<typeof spyOn>;

  beforeEach(() => {
    errors = spyOn(console, "error").mockImplementation(() => {});
  });
  afterEach(() => {
    globalThis.fetch = realFetch;
    errors.mockRestore();
  });

  function answering(status: number, body: unknown) {
    const sent = mock((_url: string, _init?: RequestInit) =>
      Promise.resolve(new Response(JSON.stringify(body), { status })),
    );
    globalThis.fetch = sent as unknown as typeof fetch;
    return sent;
  }

  // run saves one change from a window still open, or shut before the reply, and lists what happened.
  async function run(open = true) {
    const steps: string[] = [];
    await saveProjectSettings(
      "acme/widgets",
      { auto_merge: false },
      {
        setStatus: (status: SettingsStatus) => steps.push(status),
        current: () => open,
        close: () => steps.push("close"),
        answered: (switches) => steps.push(`answered ${switches.auto_merge}`),
        ended: () => steps.push("ended"),
      },
    );
    return steps;
  }

  const ANSWER = {
    repository: "acme/widgets",
    auto_merge: false,
    front_end: true,
    clear_blockers: true,
  };

  it("sends only what changed, in one request, then closes with the answer kept", async () => {
    const sent = answering(200, ANSWER);
    expect(await run()).toEqual(["saving", "answered false", "ended", "close"]);
    expect(sent).toHaveBeenCalledTimes(1);
    expect(sent.mock.calls[0]?.[0]).toBe("/api/projects/settings");
    expect(JSON.parse(String(sent.mock.calls[0]?.[1]?.body))).toEqual({
      repository: "acme/widgets",
      auto_merge: false,
    });
  });

  it.each([
    ["is refused", 500, "no"],
    ["finds the project gone", 404, "no"],
    ["answers another shape", 200, { repository: "acme/widgets", auto_merge: "off" }],
  ])(
    "stays open as not saved, and has the list read again, when a save %s",
    async (_, status, body) => {
      answering(status, body);
      expect(await run()).toEqual(["saving", "ended", "failed"]);
      expect(errors).toHaveBeenCalledWith("projectSettingsNotSaved", expect.any(Error));
    },
  );

  it("ends a save that never answers as not saved at its deadline, then reads the list again", async () => {
    const deadline = new AbortController();
    const timeout = spyOn(AbortSignal, "timeout").mockReturnValue(deadline.signal);
    globalThis.fetch = mock(
      (_url: string, init?: RequestInit) =>
        new Promise((_, reject) => {
          init?.signal?.addEventListener("abort", () => reject(new Error("timed out")));
        }),
    ) as unknown as typeof fetch;
    try {
      const steps = run();
      deadline.abort();
      expect(await steps).toEqual(["saving", "ended", "failed"]);
      expect(timeout).toHaveBeenCalledWith(15_000);
    } finally {
      timeout.mockRestore();
    }
  }, 1000);

  it("keeps the answer of a save whose window was shut, and touches no window", async () => {
    answering(200, ANSWER);
    expect(await run(false)).toEqual(["saving", "answered false", "ended"]);
    answering(500, "no");
    expect(await run(false)).toEqual(["saving", "ended"]);
  });
});
