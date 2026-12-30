import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { isGitHubMinutes, pauseWords, utcDate } from "./minutes";
import { GitHubMinutesBanner } from "./minutes-banner";

const PAUSE = {
  account: "octo",
  reason: "GitHub Actions minutes are used up",
  paused_at: "2026-10-15T09:00:00Z",
  until: "2026-11-01T00:00:00Z",
};

describe("isGitHubMinutes", () => {
  it("accepts the endpoint's pause list", () => {
    expect(isGitHubMinutes({ pauses: [PAUSE] })).toBe(true);
    expect(isGitHubMinutes({ pauses: [] })).toBe(true);
  });

  it("rejects a malformed pause or timestamp", () => {
    expect(isGitHubMinutes({ pauses: [{ ...PAUSE, until: "not a date" }] })).toBe(false);
    expect(
      isGitHubMinutes({
        pauses: [{ account: 7, reason: "x", paused_at: PAUSE.paused_at, until: PAUSE.until }],
      }),
    ).toBe(false);
    expect(isGitHubMinutes({})).toBe(false);
  });
});

describe("minutes words", () => {
  it("prints the first of the next month in UTC", () => {
    expect(utcDate("2026-11-01T00:00:00Z")).toBe("1 Nov 2026");
    expect(utcDate("2026-11-01T00:00:00Z")).not.toBe("31 Oct 2026");
  });

  it("says why private builds are paused and when they resume", () => {
    const words = pauseWords(PAUSE);
    expect(words).toContain("GitHub Actions minutes are used up for octo");
    expect(words).toContain("Private builds are paused until 1 Nov 2026 (UTC)");
    expect(words).toContain("Public builds continue");
  });
});

describe("GitHubMinutesBanner", () => {
  it("shows the pause, why and expected end", () => {
    const html = renderToStaticMarkup(
      createElement(GitHubMinutesBanner, {
        read: { status: "ready", body: { pauses: [PAUSE] }, url: "/api/github-minutes" },
      }),
    );
    expect(html).toContain("GitHub Actions minutes are used up for octo");
    expect(html).toContain("1 Nov 2026 (UTC)");
    expect(html).toContain("Public builds continue");
  });

  it("draws nothing while loading, on failure, or with no pause", () => {
    expect(
      renderToStaticMarkup(createElement(GitHubMinutesBanner, { read: { status: "loading" } })),
    ).toBe("");
    expect(
      renderToStaticMarkup(
        createElement(GitHubMinutesBanner, {
          read: { status: "error", url: "/api/github-minutes" },
        }),
      ),
    ).toBe("");
    expect(
      renderToStaticMarkup(
        createElement(GitHubMinutesBanner, {
          read: { status: "ready", body: { pauses: [] }, url: "/api/github-minutes" },
        }),
      ),
    ).toBe("");
  });
});
