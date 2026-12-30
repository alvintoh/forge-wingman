import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import type { Read } from "../stats/use-read";
import { type GitHubMinutes, isGitHubMinutes, pauseWords } from "./minutes";
import { GitHubMinutesBanner } from "./minutes-banner";

const PAUSE = {
  account: "octo",
  reason: "GitHub Actions minutes are used up or a payment failed",
  until: "2026-11-01T00:00:00Z",
};
const WORDS =
  "GitHub Actions minutes are used up or a payment failed for octo. Private builds are paused until 1 Nov 2026, 11:00. One is tried each day in case GitHub allows it sooner. Public builds continue.";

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
  it("says why, until when in Sydney, and what carries on", () => {
    expect(pauseWords(PAUSE)).toBe(WORDS);
  });

  const draw = (read: Read<GitHubMinutes>) =>
    renderToStaticMarkup(createElement(GitHubMinutesBanner, { read }));
  const url = "/api/github-minutes";

  it("is drawn for each paused account", () => {
    const html = draw({
      status: "ready",
      body: { pauses: [PAUSE, { ...PAUSE, account: "acme" }] },
      url,
    });
    expect(html).toContain(WORDS);
    expect(html).toContain("failed for acme.");
  });

  it("draws nothing while loading, after a failed read, or with no pause", () => {
    expect(draw({ status: "loading" })).toBe("");
    expect(draw({ status: "error", url })).toBe("");
    expect(draw({ status: "ready", body: { pauses: [] }, url })).toBe("");
  });
});
