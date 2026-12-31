import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import type { Read } from "../stats/use-read";
import { type GitHubMinutes, isGitHubMinutes, PAUSE_WHY, pauseWords } from "./minutes";
import { GitHubMinutesNote } from "./minutes-note";

const PAUSE = {
  account: "octo",
  reason: "GitHub Actions minutes are used up or a payment failed",
  until: "2026-11-01T00:00:00Z",
};
const WORDS = "Private builds paused until 1 Nov 2026, 11:00";

describe("isGitHubMinutes", () => {
  it("accepts a list of pauses, empty or not", () => {
    expect(isGitHubMinutes({ pauses: [PAUSE] })).toBe(true);
    expect(isGitHubMinutes({ pauses: [] })).toBe(true);
  });

  it.each([
    ["no list", {}],
    ["no account", { pauses: [{ ...PAUSE, account: 7 }] }],
    ["no reason", { pauses: [{ ...PAUSE, reason: null }] }],
    ["an end that is no instant", { pauses: [{ ...PAUSE, until: "not a date" }] }],
  ])("rejects %s", (_name, body) => {
    expect(isGitHubMinutes(body)).toBe(false);
  });
});

describe("the pause", () => {
  it("says until when in Sydney, and whose when it is named", () => {
    expect(pauseWords(PAUSE, false)).toBe(WORDS);
    expect(pauseWords(PAUSE, true)).toBe(`${WORDS} for octo`);
  });

  const draw = (read: Read<GitHubMinutes>) =>
    renderToStaticMarkup(createElement(GitHubMinutesNote, { read }));
  const url = "/api/github-minutes";

  it("draws one pause without its account, and why under it", () => {
    const html = draw({ status: "ready", body: { pauses: [PAUSE] }, url });
    expect(html).toContain(`${WORDS}</p>`);
    expect(html).toContain("GitHub minutes used up or a payment failed</p>");
  });

  it("names the accounts when more than one is paused, and says why once", () => {
    const html = draw({
      status: "ready",
      body: { pauses: [PAUSE, { ...PAUSE, account: "acme", until: "2026-12-01T00:00:00Z" }] },
      url,
    });
    expect(html).toContain(`${WORDS} for octo</p>`);
    expect(html).toContain("Private builds paused until 1 Dec 2026, 11:00 for acme</p>");
    expect(html.split(PAUSE_WHY)).toHaveLength(2);
  });

  it("holds only an empty status region while loading, after a failed read, or with no pause", () => {
    const empty = '<div role="status"></div>';
    expect(draw({ status: "loading" })).toBe(empty);
    expect(draw({ status: "error", url })).toBe(empty);
    expect(draw({ status: "ready", body: { pauses: [] }, url })).toBe(empty);
  });
});
