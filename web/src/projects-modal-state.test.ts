import { describe, expect, it, mock } from "bun:test";
import { closeProjects, followAddress, scrolledUnder } from "./projects-modal-state";

describe("followAddress", () => {
  it("keeps a modal See all opened while the address stays at the Overview's", () => {
    const place = { open: true, atProjects: false };
    expect(followAddress(place, false)).toBe(place);
  });

  it("keeps a modal closed at /projects shut until the address leaves", () => {
    const place = { open: false, atProjects: true };
    expect(followAddress(place, true)).toBe(place);
  });

  it("opens the modal when the address arrives at /projects", () => {
    expect(followAddress({ open: false, atProjects: false }, true)).toEqual({
      open: true,
      atProjects: true,
    });
  });

  it("closes the modal when the address leaves /projects", () => {
    expect(followAddress({ open: true, atProjects: true }, false)).toEqual({
      open: false,
      atProjects: false,
    });
  });
});

describe("closeProjects", () => {
  function steps() {
    return { shut: mock(() => {}), leave: mock(() => {}), refocus: mock(() => {}) };
  }

  it("leaves /projects for the Overview's address", () => {
    const s = steps();
    closeProjects(true, s);
    expect(s.shut).toHaveBeenCalledTimes(1);
    expect(s.leave).toHaveBeenCalledTimes(1);
    expect(s.refocus).toHaveBeenCalledTimes(1);
  });

  it("stays at the Overview's address when See all opened it", () => {
    const s = steps();
    closeProjects(false, s);
    expect(s.shut).toHaveBeenCalledTimes(1);
    expect(s.leave).not.toHaveBeenCalled();
    expect(s.refocus).toHaveBeenCalledTimes(1);
  });
});

describe("scrolledUnder", () => {
  it("draws no edge at the top of the list", () => {
    expect(scrolledUnder(0)).toBe(false);
  });

  it("draws the edge once the list has moved", () => {
    expect(scrolledUnder(1)).toBe(true);
  });
});
