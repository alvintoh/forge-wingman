import { afterEach, beforeEach, describe, expect, it, mock, spyOn } from "bun:test";
import type { SavedAnswer } from "./save-state";
import {
  EMPTY_FORM,
  afterSave,
  canSave,
  formView,
  isChanged,
  isSavable,
  restage,
  saveStaged,
  saveWhenAllowed,
  statusWords,
  withStaged,
} from "./save-state";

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
  const fetchSpy = mock((_url: string, _init?: RequestInit) =>
    Promise.resolve(new Response(JSON.stringify(body), { status })),
  );
  globalThis.fetch = fetchSpy as unknown as typeof fetch;
  return fetchSpy;
}

function handlers() {
  return mock((_answer: SavedAnswer) => {});
}

describe("staging Poll every", () => {
  it("stages the other segment as a change and drops it once the saved one is chosen again", () => {
    const staged = restage({}, "pollMinutes", 10, 15);
    expect(staged).toEqual({ pollMinutes: 10 });
    expect(isChanged(staged)).toBe(true);
    expect(statusWords({ saving: false, changed: true, lastSaved: {} })).toBe(
      "Change not saved yet.",
    );
    expect(isChanged(restage(staged, "pollMinutes", 15, 15))).toBe(false);
  });
});

describe("saveStaged", () => {
  it("posts a staged interval to the poll-interval endpoint and hands back its answer", async () => {
    const fetchSpy = answering(200, { poll_minutes: 10 });
    const on = handlers();
    const result = await saveStaged({ pollMinutes: 10 }, on);
    expect(fetchSpy.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      ["/api/poll-interval", "POST", '{"poll_minutes":10}'],
    ]);
    expect(on.mock.calls).toEqual([[{ setting: "pollMinutes", minutes: 10 }]]);
    expect(result).toEqual({ failed: [], done: ["pollMinutes"] });
  });

  it("posts nothing for an interval that is not staged", async () => {
    const fetchSpy = answering(200, { enabled: true });
    const on = handlers();
    await saveStaged({ autoMerge: true }, on);
    expect(fetchSpy.mock.calls.map(([url]) => url)).toEqual(["/api/auto-merge"]);
    expect(on.mock.calls).toEqual([[{ setting: "autoMerge", enabled: true }]]);
  });

  it("keeps the interval failed when the endpoint refuses it or answers another shape", async () => {
    for (const [status, body] of [
      [400, {}],
      [200, { minutes: 10 }],
    ] as const) {
      answering(status, body);
      const on = handlers();
      expect(await saveStaged({ pollMinutes: 10 }, on)).toEqual({
        failed: ["pollMinutes"],
        done: [],
      });
      expect(on).not.toHaveBeenCalled();
    }
    expect(errors).toHaveBeenCalledWith("configNotSaved", "pollMinutes", expect.any(Error));
  });
});

const SAVED = {
  autoMerge: true,
  avoidPeak: true,
  runsAtOnce: null,
  reviewWip: null,
  pollMinutes: 15,
};

describe("a save of Poll every", () => {
  it("leaves nothing staged, shows the saved interval and says what it saved", async () => {
    answering(200, { poll_minutes: 10 });
    let form = withStaged(EMPTY_FORM, "pollMinutes", 10, 15);
    expect(formView(SAVED, form, false).changed).toBe(true);
    expect(formView(SAVED, form, false).shown.pollMinutes).toBe(10);
    await saveStaged(form.staged, (answer) => {
      form = afterSave(form, answer);
    });
    const view = formView(SAVED, form, false);
    expect(view.changed).toBe(false);
    expect(view.shown.pollMinutes).toBe(10);
    expect(view.saved.pollMinutes).toBe(10);
    expect(view.status).toBe("Saved. Poll every is now 10 minutes.");
  });

  it("stops saying what it saved at the next change", () => {
    const saved = afterSave(EMPTY_FORM, { setting: "pollMinutes", minutes: 10 });
    const next = withStaged(saved, "pollMinutes", 15, 10);
    expect(formView(SAVED, next, false).status).toBe("Change not saved yet.");
    expect(formView(SAVED, withStaged(next, "pollMinutes", 10, 10), false).status).toBe(
      "No changes to save.",
    );
  });
});

describe("a save of Review WIP", () => {
  it("posts the typed whole number and says what it saved", async () => {
    const fetchSpy = answering(200, { review_wip: 4 });
    const on = handlers();
    const result = await saveStaged({ reviewWip: "4" }, on);
    expect(fetchSpy.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      ["/api/review-wip", "POST", '{"review_wip":4}'],
    ]);
    expect(on.mock.calls).toEqual([[{ setting: "reviewWip", reviewWip: 4 }]]);
    expect(result).toEqual({ failed: [], done: ["reviewWip"] });

    const form = afterSave(withStaged(EMPTY_FORM, "reviewWip", "4", "3"), {
      setting: "reviewWip",
      reviewWip: 4,
    });
    const view = formView({ ...SAVED, reviewWip: 3 }, form, false);
    expect(view.status).toBe("Saved. Review WIP is now 4.");
    expect(view.shown.reviewWip).toBe("4");
    expect(view.saved.reviewWip).toBe(4);
  });

  it("refuses text that is not a whole number without posting it", async () => {
    const fetchSpy = answering(200, { review_wip: 4 });
    const on = handlers();
    expect(await saveStaged({ reviewWip: "1.5" }, on)).toEqual({
      failed: ["reviewWip"],
      done: [],
    });
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(on).not.toHaveBeenCalled();
    expect(errors).toHaveBeenCalledWith("configNotSaved", "reviewWip", expect.any(Error));
  });

  it("fails an empty Review WIP without posting it", async () => {
    const fetchSpy = answering(200, { review_wip: 4 });
    const on = handlers();
    expect(await saveStaged({ reviewWip: "" }, on)).toEqual({
      failed: ["reviewWip"],
      done: [],
    });
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(on).not.toHaveBeenCalled();
    expect(errors).toHaveBeenCalledWith("configNotSaved", "reviewWip", expect.any(Error));
  });

  it("keeps a whole number the endpoint refuses failed, without adopting it", async () => {
    const fetchSpy = answering(400, {});
    const on = handlers();
    expect(await saveStaged({ reviewWip: "25" }, on)).toEqual({
      failed: ["reviewWip"],
      done: [],
    });
    expect(fetchSpy.mock.calls.map(([url, init]) => [url, init?.body])).toEqual([
      ["/api/review-wip", '{"review_wip":25}'],
    ]);
    expect(on).not.toHaveBeenCalled();
    expect(errors).toHaveBeenCalledWith("configNotSaved", "reviewWip", expect.any(Error));
  });

  it("stages a value outside 1 to 20 or not whole as a change the page refuses to save", () => {
    const staged = restage({}, "reviewWip", "25", "3");
    expect(staged).toEqual({ reviewWip: "25" });
    expect(isSavable(staged)).toBe(false);
    expect(isChanged(staged)).toBe(true);
    expect(isSavable({ reviewWip: "" })).toBe(false);
    expect(isSavable({ reviewWip: "1.5" })).toBe(false);
    expect(isSavable({ reviewWip: "0" })).toBe(false);
    expect(isSavable({ reviewWip: "1" })).toBe(true);
    expect(isSavable({ reviewWip: "20" })).toBe(true);
    expect(isSavable({})).toBe(true);
    expect(isSavable({ pollMinutes: 10 })).toBe(true);
  });

  it("shows a typed value outside 1 to 20 as no change to save, as the drawing has it", () => {
    const form = withStaged(EMPTY_FORM, "reviewWip", "25", "3");
    const view = formView({ ...SAVED, reviewWip: 3 }, form, false);
    expect(view.shown.reviewWip).toBe("25");
    expect(view.changed).toBe(false);
    expect(view.valid).toBe(false);
    expect(view.status).toBe("No changes to save.");
    expect(canSave({ ...view, saving: false })).toBe(false);
  });

  it("keeps SAVE inactive while another change waits behind a Review WIP out of range", () => {
    const form = withStaged(withStaged(EMPTY_FORM, "pollMinutes", 10, 15), "reviewWip", "25", "3");
    const view = formView({ ...SAVED, reviewWip: 3 }, form, false);
    expect(view.changed).toBe(true);
    expect(view.valid).toBe(false);
    expect(view.status).toBe("Change not saved yet.");
    expect(canSave({ ...view, saving: false })).toBe(false);
  });

  it("lets SAVE run for a Review WIP below Runs per repo, which only warns", () => {
    const form = withStaged(EMPTY_FORM, "reviewWip", "3", "5");
    const view = formView({ ...SAVED, reviewWip: 5 }, form, false);
    expect(view.changed).toBe(true);
    expect(view.valid).toBe(true);
    expect(view.status).toBe("Change not saved yet.");
    expect(canSave({ ...view, saving: false })).toBe(true);
  });

  it("reads Saving… while a Review WIP save runs", () => {
    const form = withStaged(EMPTY_FORM, "reviewWip", "8", "5");
    const view = formView({ ...SAVED, reviewWip: 5 }, form, true);
    expect(view.status).toBe("Saving…");
    expect(canSave({ ...view, saving: true })).toBe(false);
  });

  it("keeps an emptied field as typed text rather than snapping back", () => {
    const form = withStaged(EMPTY_FORM, "reviewWip", "", "3");
    const view = formView({ ...SAVED, reviewWip: 3 }, form, false);
    expect(view.shown.reviewWip).toBe("");
    expect(view.valid).toBe(false);
  });
});

describe("canSave", () => {
  const ready = { changed: true, valid: true, saving: false };

  it("allows a save only when something changed, everything is valid and none is running", () => {
    expect(canSave(ready)).toBe(true);
    expect(canSave({ ...ready, changed: false })).toBe(false);
    expect(canSave({ ...ready, valid: false })).toBe(false);
    expect(canSave({ ...ready, saving: true })).toBe(false);
  });
});

describe("saveWhenAllowed", () => {
  it("runs the save only when the form may be saved, so an inactive SAVE does nothing", async () => {
    const run = mock(async () => {});
    expect(await saveWhenAllowed({ changed: true, valid: true, saving: false }, run)).toBe(true);
    expect(run).toHaveBeenCalledTimes(1);
    expect(await saveWhenAllowed({ changed: true, valid: false, saving: false }, run)).toBe(false);
    expect(await saveWhenAllowed({ changed: false, valid: true, saving: false }, run)).toBe(false);
    expect(await saveWhenAllowed({ changed: true, valid: true, saving: true }, run)).toBe(false);
    expect(run).toHaveBeenCalledTimes(1);
  });
});

describe("statusWords after a save", () => {
  it("names both values when runs at once and Poll every saved together", () => {
    expect(
      statusWords({
        saving: false,
        changed: false,
        lastSaved: { runsAtOnce: 3, pollMinutes: 10 },
      }),
    ).toBe("Saved. Runs at once is now 3 and Poll every is now 10 minutes.");
  });
});
