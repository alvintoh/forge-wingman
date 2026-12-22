import { describe, expect, it } from "bun:test";
import { isConfigView, isPollIntervalView, markText } from "./types";

describe("isPollIntervalView", () => {
  it("accepts 10 and 15 minutes and refuses any other interval", () => {
    expect(isPollIntervalView({ poll_minutes: 10 })).toBe(true);
    expect(isPollIntervalView({ poll_minutes: 15 })).toBe(true);
    expect(isPollIntervalView({ poll_minutes: 5 })).toBe(false);
    expect(isPollIntervalView({ poll_minutes: "10" })).toBe(false);
  });
});

describe("markText and the markers the configuration read checks", () => {
  it("words the two marks and nothing else", () => {
    expect(markText("new")).toBe("New");
    expect(markText("price_changed")).toBe("Price changed");
    expect(markText("retired")).toBeNull();
    expect(markText(undefined)).toBeNull();
  });

  it("accepts markers as a map of strings and refuses another shape or a missing field", () => {
    const body = { phases: [], concurrency: { review_wip: 3, platform_cap: 20 }, peak_windows: [] };
    expect(isConfigView({ ...body, markers: { "glm-5.3": "new" } })).toBe(true);
    expect(isConfigView({ ...body, markers: {} })).toBe(true);
    expect(isConfigView({ ...body, markers: ["new"] })).toBe(false);
    expect(isConfigView({ ...body, markers: { a: 1 } })).toBe(false);
    expect(isConfigView(body)).toBe(false);
  });
});
