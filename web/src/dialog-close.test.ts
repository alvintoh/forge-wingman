import { describe, expect, it, mock } from "bun:test";
import { pressedScrim, whenShut } from "./dialog-close";

describe("whenShut", () => {
  it("runs for a dialog that the close left shut", () => {
    const onShut = mock(() => {});
    whenShut({ open: false }, onShut);
    expect(onShut).toHaveBeenCalledTimes(1);
  });

  it("does not run for a close event that lands after the dialog opened again", () => {
    const onShut = mock(() => {});
    whenShut({ open: true }, onShut);
    expect(onShut).not.toHaveBeenCalled();
  });
});

describe("pressedScrim", () => {
  const box = { left: 10, right: 110, top: 20, bottom: 220 };

  it("counts a press inside the box, its edge included, as the dialog's own", () => {
    expect(pressedScrim(box, 60, 120)).toBe(false);
    expect(pressedScrim(box, 10, 20)).toBe(false);
    expect(pressedScrim(box, 110, 220)).toBe(false);
  });

  it("counts a press past any side of the box as the scrim", () => {
    expect(pressedScrim(box, 9, 120)).toBe(true);
    expect(pressedScrim(box, 111, 120)).toBe(true);
    expect(pressedScrim(box, 60, 19)).toBe(true);
    expect(pressedScrim(box, 60, 221)).toBe(true);
  });
});
