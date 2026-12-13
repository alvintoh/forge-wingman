import { describe, expect, it, mock } from "bun:test";
import {
  closeProjects,
  followAddress,
  noteRemoval,
  returnFocus,
  scrolledUnder,
  shutModal,
  syncModal,
} from "./projects-modal-state";

describe("followAddress", () => {
  it("keeps a modal See all opened while the address stays at the Overview's", () => {
    const place = { open: true, atProjects: false, removed: "" };
    expect(followAddress(place, false)).toBe(place);
  });

  it("keeps a modal closed at /projects shut until the address leaves", () => {
    const place = { open: false, atProjects: true, removed: "" };
    expect(followAddress(place, true)).toBe(place);
  });

  it("opens the modal when the address arrives at /projects", () => {
    expect(followAddress({ open: false, atProjects: false, removed: "" }, true)).toEqual({
      open: true,
      atProjects: true,
      removed: "",
    });
  });

  it("closes the modal and drops a removal's line when the address leaves /projects", () => {
    expect(
      followAddress({ open: true, atProjects: true, removed: "a was removed." }, false),
    ).toEqual({ open: false, atProjects: false, removed: "" });
  });
});

describe("a removal's line", () => {
  it("is set under the title by a removal", () => {
    expect(noteRemoval({ open: true, atProjects: false, removed: "" }, "a was removed.")).toEqual({
      open: true,
      atProjects: false,
      removed: "a was removed.",
    });
  });

  it("is cleared when the modal shuts", () => {
    expect(shutModal({ open: true, atProjects: true, removed: "a was removed." })).toEqual({
      open: false,
      atProjects: true,
      removed: "",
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

describe("returnFocus", () => {
  function target() {
    return { focus: mock(() => {}) };
  }

  it("focuses See all while it is on the page", () => {
    const [seeAll, heading] = [target(), target()];
    returnFocus([seeAll, heading]);
    expect(seeAll.focus).toHaveBeenCalledTimes(1);
    expect(heading.focus).not.toHaveBeenCalled();
  });

  it("falls back to the next target when See all is gone", () => {
    const heading = target();
    returnFocus([null, heading]);
    expect(heading.focus).toHaveBeenCalledTimes(1);
  });

  it("does nothing when no target is on the page", () => {
    expect(() => returnFocus([null, null])).not.toThrow();
  });
});

describe("syncModal", () => {
  function dialog(open: boolean) {
    return { open, showModal: mock(() => {}), close: mock(() => {}) };
  }

  it("shows a shut dialog as a modal and focuses its title", () => {
    const d = dialog(false);
    const focus = mock(() => {});
    syncModal(d, true, focus);
    expect(d.showModal).toHaveBeenCalledTimes(1);
    expect(focus).toHaveBeenCalledTimes(1);
  });

  it("does not show a dialog that is already open, and still focuses its title", () => {
    const d = dialog(true);
    const focus = mock(() => {});
    syncModal(d, true, focus);
    expect(d.showModal).not.toHaveBeenCalled();
    expect(focus).toHaveBeenCalledTimes(1);
  });

  it("closes an open dialog without moving focus", () => {
    const d = dialog(true);
    const focus = mock(() => {});
    syncModal(d, false, focus);
    expect(d.close).toHaveBeenCalledTimes(1);
    expect(focus).not.toHaveBeenCalled();
  });

  it("leaves a shut dialog shut", () => {
    const d = dialog(false);
    syncModal(d, false, () => {});
    expect(d.close).not.toHaveBeenCalled();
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
