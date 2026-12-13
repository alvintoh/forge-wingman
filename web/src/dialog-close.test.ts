import { describe, expect, it, mock } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { LOCK_SCROLL, closeOnScrim, pressedScrim, whenShut } from "./dialog-close";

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

describe("closeOnScrim", () => {
  const dialog = { getBoundingClientRect: () => ({ left: 10, right: 110, top: 20, bottom: 220 }) };

  it("closes for a press on the dialog outside its box", () => {
    const close = mock(() => {});
    closeOnScrim({ target: dialog, currentTarget: dialog, clientX: 5, clientY: 5 }, close);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("stays open for a press on the dialog's own border", () => {
    const close = mock(() => {});
    closeOnScrim({ target: dialog, currentTarget: dialog, clientX: 10, clientY: 50 }, close);
    expect(close).not.toHaveBeenCalled();
  });

  it("stays open for a press on an element inside the panel, wherever it reports", () => {
    const close = mock(() => {});
    const inner = {};
    closeOnScrim({ target: inner, currentTarget: dialog, clientX: 5, clientY: 5 }, close);
    expect(close).not.toHaveBeenCalled();
  });
});

describe("LOCK_SCROLL", () => {
  it("names the attribute index.css locks the page's scroll by", () => {
    const [name] = Object.keys(LOCK_SCROLL);
    const css = readFileSync(join(import.meta.dir, "index.css"), "utf8");
    expect(css).toMatch(
      new RegExp(`:root:has\\(dialog\\[${name}\\]\\[open\\]\\)\\s*\\{\\s*overflow: hidden;`),
    );
  });
});
