import { afterEach, beforeEach, describe, expect, it, mock, spyOn } from "bun:test";
import type { Form, SavedAnswer } from "./save-state";
import {
  EMPTY_FORM,
  afterSave,
  canSave,
  failureWords,
  formView,
  isChanged,
  isSavable,
  restage,
  saveForm,
  saveStaged,
  saveWhenAllowed,
  statusWords,
  withStaged,
  withoutStaged,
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
    expect(result).toEqual({ failed: [], done: ["pollMinutes"], refused: {} });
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
        refused: {},
      });
      expect(on).not.toHaveBeenCalled();
    }
    expect(errors).toHaveBeenCalledWith("configNotSaved", "pollMinutes", expect.any(Error));
  });
});

const SAVED = {
  autoMerge: true,
  projects: null,
  avoidPeak: true,
  models: null,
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
    const saved = afterSave(EMPTY_FORM, {
      setting: "pollMinutes",
      minutes: 10,
    });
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
    expect(result).toEqual({ failed: [], done: ["reviewWip"], refused: {} });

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
      refused: {},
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
      refused: {},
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
      refused: {},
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

const CHOICE = {
  plan: "muse-spark-1.3",
  build: "deepseek-v4.1-flash",
  review: "unlisted-model-9",
  options: ["deepseek-v4.1-flash", "muse-spark-1.3", "unlisted-model-9"],
  invalid: [],
};
const WITH_MODELS = { ...SAVED, models: CHOICE };

describe("staging a model", () => {
  it("shows the staged model, changes nothing saved and says the change is not saved", () => {
    const form = withStaged(EMPTY_FORM, "buildModel", "unlisted-model-9", "deepseek-v4.1-flash");
    const view = formView(WITH_MODELS, form, false);
    expect(view.shown.models).toEqual({
      plan: "muse-spark-1.3",
      build: "unlisted-model-9",
      review: "unlisted-model-9",
    });
    expect(view.saved.models).toEqual(CHOICE);
    expect(view.changed).toBe(true);
    expect(view.status).toBe("Change not saved yet.");
  });

  it("is no change once the saved model is chosen again", () => {
    const staged = restage({}, "planModel", "unlisted-model-9", "muse-spark-1.3");
    expect(isChanged(restage(staged, "planModel", "muse-spark-1.3", "muse-spark-1.3"))).toBe(false);
  });

  it("shows no models until they are read", () => {
    expect(formView(SAVED, EMPTY_FORM, false).shown.models).toBeNull();
  });

  it("shows the stored model of a phase whose model is no longer offered", () => {
    const stale = { ...CHOICE, build: "retired-model", invalid: ["build"] };
    expect(formView({ ...SAVED, models: stale }, EMPTY_FORM, false).shown.models?.build).toBe(
      "retired-model",
    );
  });
});

describe("saving a model", () => {
  it("posts every changed model in one request and hands back its answer", async () => {
    const fetchSpy = answering(200, CHOICE);
    const on = handlers();
    const result = await saveStaged(
      { reviewModel: "unlisted-model-9", planModel: "muse-spark-1.3" },
      on,
    );
    expect(fetchSpy.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      [
        "/api/model-choice",
        "POST",
        '{"models":{"plan":"muse-spark-1.3","review":"unlisted-model-9"}}',
      ],
    ]);
    expect(on.mock.calls).toEqual([
      [
        {
          setting: "models",
          choice: CHOICE,
          changed: ["planModel", "reviewModel"],
        },
      ],
    ]);
    expect(result).toEqual({
      failed: [],
      done: ["planModel", "reviewModel"],
      refused: {},
    });
  });

  it("adopts the answer, leaves nothing staged and says what it saved", async () => {
    answering(200, { ...CHOICE, build: "unlisted-model-9" });
    let form = withStaged(EMPTY_FORM, "buildModel", "unlisted-model-9", "deepseek-v4.1-flash");
    await saveStaged(form.staged, (answer) => {
      form = afterSave(form, answer);
    });
    const view = formView(WITH_MODELS, form, false);
    expect(view.changed).toBe(false);
    expect(view.saved.models?.build).toBe("unlisted-model-9");
    expect(view.shown.models?.build).toBe("unlisted-model-9");
    expect(view.status).toBe("Saved. Build model is now Unlisted Model 9.");
  });

  it("keeps a refused model failed with the endpoint's reason and saves no answer", async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response("unlisted-model-9 is not a model the plan offers\n", {
          status: 400,
        }),
      )) as unknown as typeof fetch;
    const on = handlers();
    expect(await saveStaged({ buildModel: "unlisted-model-9" }, on)).toEqual({
      failed: ["buildModel"],
      done: [],
      refused: { buildModel: "unlisted-model-9 is not a model the plan offers" },
    });
    expect(on).not.toHaveBeenCalled();
  });

  it("fails a model the endpoint answers in another shape without a reason", async () => {
    answering(200, { plan: "x" });
    expect(await saveStaged({ planModel: "x" }, handlers())).toEqual({
      failed: ["planModel"],
      done: [],
      refused: {},
    });
  });

  it("does not read a 400 from another endpoint as a reason", async () => {
    globalThis.fetch = (() =>
      Promise.resolve(new Response("a reason\n", { status: 400 }))) as unknown as typeof fetch;
    expect((await saveStaged({ pollMinutes: 10 }, handlers())).refused).toEqual({});
  });
});

describe("a refused model", () => {
  it("shows the previous model again once it is no longer staged", () => {
    const staged = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    expect(formView(WITH_MODELS, staged, false).shown.models?.plan).toBe("unlisted-model-9");
    const form = withoutStaged(staged, ["planModel"]);
    const view = formView(WITH_MODELS, form, false);
    expect(view.shown.models?.plan).toBe("muse-spark-1.3");
    expect(view.changed).toBe(false);
  });

  it("is worded with its reason beside the model that was not saved", () => {
    expect(failureWords(["planModel"], [], { planModel: "not offered" })).toBe(
      "Plan model could not be saved. not offered",
    );
    expect(
      failureWords(["planModel"], ["pollMinutes"], {
        planModel: "not offered",
      }),
    ).toBe("Plan model could not be saved. not offered Poll every was saved.");
  });
});

describe("saveForm", () => {
  it("drops a refused model from the form, keeps the saved one shown and answers its words", async () => {
    globalThis.fetch = (() =>
      Promise.resolve(new Response("not offered\n", { status: 400 }))) as unknown as typeof fetch;
    let form = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    const failure = await saveForm(
      form.staged,
      (answer) => {
        form = afterSave(form, answer);
      },
      (change) => {
        form = change(form);
      },
      () => {},
    );
    expect(failure).toBe("Plan model could not be saved. not offered");
    expect(formView(WITH_MODELS, form, false).shown.models?.plan).toBe("muse-spark-1.3");
  });

  it("answers null and applies each answer when everything saved", async () => {
    answering(200, { ...CHOICE, plan: "unlisted-model-9" });
    let form = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    const failure = await saveForm(
      form.staged,
      (answer) => {
        form = afterSave(form, answer);
      },
      (change) => {
        form = change(form);
      },
      () => {},
    );
    expect(failure).toBeNull();
    expect(formView(WITH_MODELS, form, false).shown.models?.plan).toBe("unlisted-model-9");
  });
});

describe("saveForm's onDone", () => {
  it("runs once after the saves, on a refusal as on success, so the marks they cleared are read again", async () => {
    for (const status of [200, 400]) {
      globalThis.fetch = (() =>
        Promise.resolve(
          new Response(status === 200 ? JSON.stringify(CHOICE) : "no\n", { status }),
        )) as unknown as typeof fetch;
      const form = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
      const done = mock(() => {});
      await saveForm(
        form.staged,
        () => {},
        () => {},
        done,
      );
      expect(done).toHaveBeenCalledTimes(1);
    }
  });

  it("runs for a setting that is not a model, whose save clears the price marks too", async () => {
    answering(400, "no");
    const form = withStaged(EMPTY_FORM, "pollMinutes", 15, 5);
    const done = mock(() => {});
    await saveForm(
      form.staged,
      () => {},
      () => {},
      done,
    );
    expect(done).toHaveBeenCalledTimes(1);
  });

  it("runs after the answers arrive, not before", async () => {
    answering(200, CHOICE);
    const order: string[] = [];
    const form = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    await saveForm(
      form.staged,
      () => order.push("saved"),
      () => {},
      () => order.push("done"),
    );
    expect(order).toEqual(["saved", "done"]);
  });
});

describe("leaving the page with a model staged", () => {
  it("shows the saved model on the form a new visit starts from, which is what BACK leaves", () => {
    const staged = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    expect(formView(WITH_MODELS, staged, false).shown.models?.plan).toBe("unlisted-model-9");
    const fresh = formView(WITH_MODELS, EMPTY_FORM, false);
    expect(fresh.shown.models?.plan).toBe("muse-spark-1.3");
    expect(fresh.changed).toBe(false);
  });
});

describe("saving several models together", () => {
  function run(form: Form) {
    return saveForm(
      form.staged,
      (answer) => {
        form = afterSave(form, answer);
      },
      (change) => {
        form = change(form);
      },
      () => {},
    ).then((failure) => ({ failure, form }));
  }

  it("saves a swap of Build and Review in the one request", async () => {
    const fetchSpy = answering(200, {
      ...CHOICE,
      build: "unlisted-model-9",
      review: "deepseek-v4.1-flash",
    });
    let form = withStaged(EMPTY_FORM, "buildModel", "unlisted-model-9", "deepseek-v4.1-flash");
    form = withStaged(form, "reviewModel", "deepseek-v4.1-flash", "unlisted-model-9");
    const { failure, form: after } = await run(form);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(failure).toBeNull();
    const view = formView(WITH_MODELS, after, false);
    expect(view.shown.models).toEqual({
      plan: "muse-spark-1.3",
      build: "unlisted-model-9",
      review: "deepseek-v4.1-flash",
    });
    expect(view.changed).toBe(false);
    expect(view.status).toBe(
      "Saved. Build model is now Unlisted Model 9 and Review model is now DeepSeek V4.1 Flash.",
    );
  });

  it("keeps every previous model, with nothing staged, when the combination is refused", async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response("build and review must differ\n", { status: 400 }),
      )) as unknown as typeof fetch;
    let form = withStaged(EMPTY_FORM, "planModel", "unlisted-model-9", "muse-spark-1.3");
    form = withStaged(form, "buildModel", "muse-spark-1.3", "deepseek-v4.1-flash");
    const { failure, form: after } = await run(form);
    expect(failure).toBe(
      "Plan model and Build model could not be saved. build and review must differ",
    );
    const view = formView(WITH_MODELS, after, false);
    expect(view.shown.models).toEqual(shownOf(CHOICE));
    expect(view.changed).toBe(false);
  });

  it("saves the models between Auto-merge and Avoid peak hours, in page order", async () => {
    const fetchSpy = answering(200, {});
    await saveStaged(
      {
        pollMinutes: 10,
        avoidPeak: true,
        reviewModel: "unlisted-model-9",
        autoMerge: true,
      },
      handlers(),
    );
    expect(fetchSpy.mock.calls.map(([url]) => url)).toEqual([
      "/api/auto-merge",
      "/api/model-choice",
      "/api/peak",
      "/api/poll-interval",
    ]);
  });

  it("says what it saved for each of the three phases, in run order", async () => {
    const choice = {
      ...CHOICE,
      plan: "unlisted-model-9",
      build: "muse-spark-1.3",
      review: "deepseek-v4.1-flash",
    };
    answering(200, choice);
    let form = withStaged(EMPTY_FORM, "reviewModel", "deepseek-v4.1-flash", "unlisted-model-9");
    form = withStaged(form, "planModel", "unlisted-model-9", "muse-spark-1.3");
    form = withStaged(form, "buildModel", "muse-spark-1.3", "deepseek-v4.1-flash");
    const { form: after } = await run(form);
    expect(formView(WITH_MODELS, after, false).status).toBe(
      "Saved. Plan model is now Unlisted Model 9 and Build model is now Muse Spark 1.3 and Review model is now DeepSeek V4.1 Flash.",
    );
  });

  it("shows a staged Review model over the saved one", () => {
    const form = withStaged(EMPTY_FORM, "reviewModel", "muse-spark-1.3", "unlisted-model-9");
    expect(formView(WITH_MODELS, form, false).shown.models?.review).toBe("muse-spark-1.3");
  });

  it("posts nothing for models when none is staged", async () => {
    const fetchSpy = answering(200, { enabled: true });
    await saveStaged({ autoMerge: true }, handlers());
    expect(fetchSpy.mock.calls.map(([url]) => url)).toEqual(["/api/auto-merge"]);
  });
});

function shownOf(choice: typeof CHOICE) {
  return { plan: choice.plan, build: choice.build, review: choice.review };
}
