import { describe, expect, it } from "bun:test";
import { SHUT, choose, pressed, pressedOutside, toggled } from "./model-list";

const CHOICES = { options: ["a", "b", "c"], chosen: "b" };
const OPEN_PLAN = { phase: "plan", active: 1 } as const;

describe("toggled", () => {
  it("opens a list on its chosen option and shuts it on a second press", () => {
    expect(toggled(SHUT, "plan", CHOICES)).toEqual({ phase: "plan", active: 1 });
    expect(toggled(OPEN_PLAN, "plan", CHOICES)).toEqual(SHUT);
  });

  it("opens on no option while the model is not one of the options", () => {
    expect(toggled(SHUT, "plan", { options: ["a", "b"], chosen: "" }).active).toBe(-1);
  });

  it("opens no list when there are no options", () => {
    expect(toggled(SHUT, "plan", { options: [], chosen: "" })).toEqual(SHUT);
    expect(pressed(SHUT, "plan", "ArrowDown", { options: [], chosen: "" }).state).toEqual(SHUT);
  });

  it("shuts the list that was open when another phase's opens", () => {
    expect(toggled(OPEN_PLAN, "build", CHOICES)).toEqual({ phase: "build", active: 1 });
  });
});

describe("pressed", () => {
  it("opens a shut list on the arrows, Enter and Space and leaves other keys alone", () => {
    for (const key of ["ArrowDown", "ArrowUp", "Enter", " "]) {
      expect(pressed(SHUT, "plan", key, CHOICES)).toEqual({
        state: OPEN_PLAN,
        choose: null,
        handled: true,
      });
    }
    expect(pressed(SHUT, "plan", "Escape", CHOICES).handled).toBe(false);
  });

  it("moves through the open list with the arrows, Home and End, stopping at either end", () => {
    const at = (key: string, active: number) =>
      pressed({ phase: "plan", active }, "plan", key, CHOICES).state.active;
    expect(at("ArrowDown", 0)).toBe(1);
    expect(at("ArrowDown", 2)).toBe(2);
    expect(at("ArrowUp", 1)).toBe(0);
    expect(at("ArrowUp", 0)).toBe(0);
    expect(at("Home", 2)).toBe(0);
    expect(at("End", 0)).toBe(2);
  });

  it("chooses the active option on Enter and Space, and shuts", () => {
    for (const key of ["Enter", " "]) {
      expect(pressed({ phase: "plan", active: 2 }, "plan", key, CHOICES)).toEqual({
        state: SHUT,
        choose: "c",
        handled: true,
      });
    }
  });

  it("does nothing on Enter or Space with no option active, until an arrow key moves", () => {
    const none = { phase: "plan", active: -1 } as const;
    for (const key of ["Enter", " "]) {
      expect(pressed(none, "plan", key, CHOICES)).toEqual({
        state: none,
        choose: null,
        handled: true,
      });
    }
    expect(pressed(none, "plan", "ArrowDown", CHOICES).state.active).toBe(0);
  });

  it("shuts without choosing when the active option is past a list that shrank", () => {
    const past = { phase: "plan", active: 5 } as const;
    expect(pressed(past, "plan", "Enter", CHOICES)).toEqual({
      state: SHUT,
      choose: null,
      handled: true,
    });
  });

  it("shuts on Escape, and on Tab without keeping the page from tabbing", () => {
    expect(pressed(OPEN_PLAN, "plan", "Escape", CHOICES)).toEqual({
      state: SHUT,
      choose: null,
      handled: true,
    });
    expect(pressed(OPEN_PLAN, "plan", "Tab", CHOICES)).toEqual({
      state: SHUT,
      choose: null,
      handled: false,
    });
  });

  it("treats another phase's open list as shut for this phase", () => {
    expect(pressed(OPEN_PLAN, "build", "ArrowDown", CHOICES).state).toEqual({
      phase: "build",
      active: 1,
    });
  });
});

describe("pressedOutside", () => {
  it("shuts the list for a press outside every select or in another phase's", () => {
    expect(pressedOutside(OPEN_PLAN, null)).toEqual(SHUT);
    expect(pressedOutside(OPEN_PLAN, "build")).toEqual(SHUT);
  });

  it("keeps the list for a press inside its own select", () => {
    expect(pressedOutside(OPEN_PLAN, "plan")).toBe(OPEN_PLAN);
  });
});

describe("choose", () => {
  it("shuts the list, hands the model on and refocuses the phase's combobox, in that order", () => {
    const calls: string[] = [];
    choose("build", "glm-5.3", {
      shut: () => calls.push("shut"),
      onChoose: (phase, model) => calls.push(`choose ${phase} ${model}`),
      focus: (phase) => calls.push(`focus ${phase}`),
    });
    expect(calls).toEqual(["shut", "choose build glm-5.3", "focus build"]);
  });
});
