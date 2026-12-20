import { describe, expect, it } from "bun:test";
import { isPageWide } from "./use-page-wide";

describe("isPageWide", () => {
  it("is wide from 820px at a 16px root font, and narrow a pixel under", () => {
    expect(isPageWide(820, 16)).toBe(true);
    expect(isPageWide(819, 16)).toBe(false);
  });

  it("follows the root font size, as a rem query does", () => {
    expect(isPageWide(820, 20)).toBe(false);
    expect(isPageWide(1025, 20)).toBe(true);
  });
});
