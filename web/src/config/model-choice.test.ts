import { describe, expect, it } from "bun:test";
import { isShownStale, listChoices } from "./model-choice";
import type { ModelChoiceView } from "./model-choice";

const VIEW: ModelChoiceView = {
  plan: "a",
  build: "gone",
  review: "b",
  options: ["a", "b"],
  invalid: ["review"],
};

const SHOWN = { plan: "a", build: "gone", review: "b" };

describe("isShownStale for a read view", () => {
  it("is false for an offered model of a phase not named invalid", () => {
    expect(isShownStale(VIEW, SHOWN, "plan")).toBe(false);
  });

  it("is true for a model that is not offered", () => {
    expect(isShownStale(VIEW, SHOWN, "build")).toBe(true);
  });

  it("is true for the saved model of a phase named invalid, though it is listed", () => {
    expect(isShownStale(VIEW, SHOWN, "review")).toBe(true);
  });

  it("is false once an offered model is staged over an invalid phase", () => {
    expect(isShownStale(VIEW, { ...SHOWN, review: "a" }, "review")).toBe(false);
  });
});

describe("listChoices", () => {
  it("offers the models read and the model shown as chosen", () => {
    expect(listChoices(VIEW, SHOWN, "plan")).toEqual({ options: ["a", "b"], chosen: "a" });
  });

  it("chooses nothing while the shown model is stale", () => {
    expect(listChoices(VIEW, SHOWN, "build").chosen).toBe("");
    expect(listChoices(VIEW, SHOWN, "review").chosen).toBe("");
  });

  it("offers nothing and chooses nothing until the models are read", () => {
    expect(listChoices(null, SHOWN, "plan")).toEqual({ options: [], chosen: "a" });
    expect(listChoices(VIEW, null, "plan")).toEqual({ options: ["a", "b"], chosen: "" });
  });
});

describe("isShownStale", () => {
  it("is false until the models and the view are read, however the model reads", () => {
    expect(isShownStale(null, SHOWN, "build")).toBe(false);
    expect(isShownStale(VIEW, null, "build")).toBe(false);
  });

  it("is true for a shown model the view no longer offers", () => {
    expect(isShownStale(VIEW, SHOWN, "build")).toBe(true);
    expect(isShownStale(VIEW, SHOWN, "plan")).toBe(false);
  });
});
