import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describeNoTouch, isNoTouch, type NoTouch } from "./no-touch";
import { NoTouchCard, NoTouchCardView } from "./no-touch-card";
import type { Read } from "./use-read";

// noTouch is the endpoint's answer with both windows full; a case overrides what it varies.
const noTouch = (over: Partial<NoTouch> = {}): NoTouch => ({
  recent: { passed: 26, prs: 30, rate: 26 / 30 },
  previous: { passed: 25, prs: 30, rate: 25 / 30 },
  ...over,
});

// windowOf is a window of that many PRs passed out of prs, with the rate the endpoint serves.
const windowOf = (passed: number, prs: number) => ({ passed, prs, rate: passed / prs });

describe("describeNoTouch", () => {
  describe("the target", () => {
    it("is met at exactly 90 percent", () => {
      const view = describeNoTouch(noTouch({ recent: windowOf(18, 20) }));
      expect(view.state).toBe("on");
      expect(view.word).toBe("On target");
      expect(view.figure).toBe("90%");
    });

    it("is missed at 89.95 percent, and the figure reads 89%, not 90%", () => {
      const view = describeNoTouch(noTouch({ recent: windowOf(1799, 2000) }));
      expect(view.state).toBe("below");
      expect(view.word).toBe("Below target");
      expect(view.figure).toBe("89%");
    });
  });

  it("prints the figure rounded down", () => {
    expect(describeNoTouch(noTouch({ recent: windowOf(55, 64) })).figure).toBe("85%");
  });

  it("words the rate line, the target and the previous window beside a figure", () => {
    const view = describeNoTouch(noTouch());
    expect(view.figure).toBe("86%");
    expect(view.target).toBe("target 90%");
    expect(view.rate).toBe("Over the last 30 back-end PRs (26 of 30)");
    expect(view.details).toEqual(["Previous 30 PRs: 83% (25 of 30)"]);
  });

  describe("under 20 back-end PRs", () => {
    it("flags too few, says how many it has and needs, and hides the figure, target and previous line", () => {
      const view = describeNoTouch(noTouch({ recent: { passed: 6, prs: 7, rate: null } }));
      expect(view.state).toBe("few");
      expect(view.word).toBe("Too few PRs");
      expect(view.rate).toBe("Only 7 back-end PRs so far; 20 needed for a rate");
      expect(view.figure).toBeNull();
      expect(view.target).toBeNull();
      expect(view.details).toEqual([]);
    });

    it("reads PR in the singular for one", () => {
      const view = describeNoTouch(noTouch({ recent: { passed: 1, prs: 1, rate: null } }));
      expect(view.rate).toBe("Only 1 back-end PR so far; 20 needed for a rate");
    });

    it("reads PRs in the plural for none", () => {
      const view = describeNoTouch(noTouch({ recent: { passed: 0, prs: 0, rate: null } }));
      expect(view.rate).toBe("Only 0 back-end PRs so far; 20 needed for a rate");
    });
  });

  describe("the previous window", () => {
    const previousOf = (previous: NoTouch["previous"]) =>
      describeNoTouch(noTouch({ previous })).details[0];

    it("says a short window holds too few for a rate", () => {
      expect(previousOf({ passed: 10, prs: 12, rate: null })).toBe(
        "Previous 12 PRs: too few for a rate (10 of 12)",
      );
    });

    it("reads PR in the singular for one", () => {
      expect(previousOf({ passed: 0, prs: 1, rate: null })).toBe(
        "Previous 1 PR: too few for a rate (0 of 1)",
      );
    });

    it("says it holds none when empty", () => {
      expect(previousOf({ passed: 0, prs: 0, rate: null })).toBe("Previous PRs: none");
    });
  });
});

describe("isNoTouch", () => {
  it("accepts both windows, a rate null under 20 included", () => {
    expect(isNoTouch(noTouch())).toBe(true);
    expect(isNoTouch(noTouch({ recent: { passed: 6, prs: 7, rate: null } }))).toBe(true);
  });

  it("rejects a body without a previous window", () => {
    const { previous: _previous, ...body } = noTouch();
    expect(isNoTouch(body)).toBe(false);
  });

  it("rejects a window counted in runs rather than PRs", () => {
    expect(isNoTouch({ ...noTouch(), recent: { passed: 26, runs: 30, rate: 0.8 } })).toBe(false);
  });

  it("rejects more passed than PRs counted", () => {
    expect(isNoTouch({ ...noTouch(), previous: { passed: 31, prs: 30, rate: 0.9 } })).toBe(false);
  });

  it("rejects no rate over 20 PRs or more", () => {
    expect(isNoTouch({ ...noTouch(), recent: { passed: 26, prs: 30, rate: null } })).toBe(false);
  });

  it("states a rate from exactly 20 PRs", () => {
    expect(isNoTouch({ ...noTouch(), recent: { passed: 18, prs: 20, rate: 0.9 } })).toBe(true);
    expect(isNoTouch({ ...noTouch(), recent: { passed: 18, prs: 20, rate: null } })).toBe(false);
  });

  it("rejects a rate over fewer than 20 PRs", () => {
    expect(isNoTouch({ ...noTouch(), previous: { passed: 4, prs: 5, rate: 0.8 } })).toBe(false);
  });

  it("rejects what is not an object", () => {
    expect(isNoTouch(null)).toBe(false);
  });
});

const card = (read: Read<NoTouch>) =>
  renderToStaticMarkup(createElement(NoTouchCardView, { read }));
const ready = (body: NoTouch): Read<NoTouch> => ({ status: "ready", body, url: "/api/no-touch" });

describe("the No-touch merges card", () => {
  it("names and defines itself, then draws the flag, figure, target and both lines", () => {
    const html = card(ready(noTouch()));
    expect(html).toContain('<section aria-labelledby="no-touch-title"');
    expect(html).toContain('<h2 id="no-touch-title"');
    expect(html).toContain("no-touch merges</h2>");
    expect(html).toContain(
      "No-touch merges is the share of back-end PRs that merged with no commit or merge from you. Higher is better.",
    );
    for (const words of [
      "Below target",
      "86%",
      "target 90%",
      "Over the last 30 back-end PRs (26 of 30)",
      "Previous 30 PRs: 83% (25 of 30)",
    ]) {
      expect(html).toContain(words);
    }
  });

  it("draws no figure, target or previous line with too few PRs", () => {
    const html = card(ready(noTouch({ recent: { passed: 6, prs: 7, rate: null } })));
    expect(html).toContain("Too few PRs");
    expect(html).toContain("Only 7 back-end PRs so far; 20 needed for a rate");
    expect(html).not.toContain("%");
    expect(html).not.toContain("Previous");
  });

  it("says it is reading over the ready card's body, held unseen and out of the reading order", () => {
    const html = renderToStaticMarkup(createElement(NoTouchCard));
    expect(html).toContain('aria-busy="true"');
    expect(html).toContain('role="status"');
    expect(html).toContain("Reading the no-touch merges…");
    expect(html).toContain('aria-hidden="true" class="invisible');
    expect(html).toContain("Over the last 30 back-end PRs (26 of 30)");
  });

  it("says it could not be read when the read fails", () => {
    const html = card({ status: "error", url: "/api/no-touch" });
    expect(html).toContain('role="alert"');
    expect(html).toContain("The no-touch merges could not be read.");
    expect(html).not.toContain("target");
  });
});
