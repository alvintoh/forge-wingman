import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { MergeStatusCard, type MergeStatusCardProps } from "./status-card";
import type { MergeState, Tile } from "./types";

const merge: MergeState = {
  switch_on: true,
  rate_value: "12.2%",
  guideline: "20.0%",
  window: 30,
  effective: true,
  reason: "on",
  rate_reason: "on",
  escaped_pr: 0,
  escaped_repo: "",
  escaped_by: 0,
  escaped_reason: "",
  escape_days: 7,
};

// The settings pill is a router Link, so the card renders inside a one-route memory router.
async function card(props: Partial<MergeStatusCardProps> = {}): Promise<string> {
  const root = createRootRoute({
    component: () => <MergeStatusCard merge={merge} {...props} />,
  });
  const router = createRouter({ routeTree: root, history: createMemoryHistory() });
  await router.load();
  return renderToString(<RouterProvider router={router} />);
}

const tile: Tile = {
  prs: [],
  asked: 30,
  agent_lines: 10,
  owner_lines: 1,
  rate: "11.8%",
  rate_value: 0.118,
  previous_rate_value: null,
  trend: "flat",
};

const on = { name: "widgets", repository: "acme/widgets", effective: true, reason: "on", tile };
const off = { ...on, effective: false, reason: "repository-off" };

// shownLine is the rate line a reader sees, not the invisible ones that size the card.
function shownLine(markup: string): string | undefined {
  return /<span class="col-start-1 row-start-1 min-w-0 wrap-anywhere">([^<]*)</.exec(markup)?.[1];
}

function stateWord(markup: string): string | undefined {
  return /role="status"[^>]*>([^<]*)</.exec(markup)?.[1];
}

describe("MergeStatusCard", () => {
  it("captions the pooled state with all projects and states the pooled rate", async () => {
    const markup = await card();
    expect(markup).toMatch(/<h2 id="auto-merge-card"[^>]*>auto-merge \(all projects\)<\/h2>/);
    expect(stateWord(markup)).toBe("Auto-merge is on");
    expect(shownLine(markup)).toBe(
      "On: 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
    );
  });

  it("captions a chosen project, cutting only its name and naming it whole", async () => {
    const name = "a-repository-with-a-very-long-name";
    const markup = await card({ project: { ...on, name } });
    const caption = /<h2 id="auto-merge-card".*?<\/h2>/s.exec(markup)?.[0] ?? "";
    expect(caption).toContain(`aria-label="auto-merge (${name})"`);
    expect(caption.replace(/<[^>]*>/g, "")).toBe(`auto-merge (${name})`);
    expect(caption).toMatch(new RegExp(`<span [^>]*class="min-w-0 truncate"[^>]*>${name}</span>`));
    expect(caption.match(/truncate/g)).toHaveLength(1);
    expect(caption).toMatch(/<h2[^>]*class="[^"]*\bflex whitespace-nowrap\b/);
  });

  it("shows a project's own state and rate while its choice is on", async () => {
    const markup = await card({ project: on });
    expect(stateWord(markup)).toBe("Auto-merge is on");
    expect(shownLine(markup)).toBe("On: 11.8% rewrite rate over its last 30 merged PRs");
  });

  it("reads off for a project whose choice is off while another project's is on", async () => {
    const markup = await card({ project: off });
    expect(stateWord(markup)).toBe("Auto-merge is off");
    expect(shownLine(markup)).toBe(
      "Off: not switched on for this project; 11.8% rewrite rate over its last 30 merged PRs",
    );
  });

  it("reserves the wider state word while auto-merge is on, out of reach of a screen reader", async () => {
    expect(await card()).toContain(
      '<span aria-hidden="true" class="invisible col-start-1 row-start-1">Auto-merge is off</span>',
    );
  });

  it("reserves the same lines whichever project is chosen", async () => {
    const sizers = (markup: string) =>
      markup
        .split('<p class="mt-1 grid')[1]
        ?.split("invisible col-start-1")
        .slice(1)
        .map((part) => /^[^>]*>([^<]*)</.exec(part)?.[1]);
    const lines = sizers(await card());
    expect(lines).toEqual([
      "On: 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
      "Off: not switched on for this project; 100.0% rewrite rate over its last 30 merged PRs",
    ]);
    expect(sizers(await card({ project: on }))).toEqual(lines);
    expect(sizers(await card({ project: off }))).toEqual(lines);
  });

  it("says who merges what as drawn", async () => {
    const markup = await card();
    expect(markup).toContain("Merges itself: any size, including open review findings.");
    expect(markup).not.toContain("You merge: front-end changes");
  });

  it("names up to two projects whose front-end changes wait when all projects are shown", async () => {
    expect(await card()).not.toContain("You merge: front-end changes");
    const one = await card({ merge: { ...merge, front_end_off: ["acme/widgets"] } });
    expect(one).toContain("You merge: front-end changes in widgets.");
    const two = await card({
      merge: { ...merge, front_end_off: ["acme/widgets", "acme/gadgets"] },
    });
    expect(two).toContain("You merge: front-end changes in widgets and gadgets.");
    const three = await card({
      merge: { ...merge, front_end_off: ["acme/widgets", "acme/gadgets", "acme/sprockets"] },
    });
    expect(three).toContain("You merge: front-end changes in widgets, gadgets and 1 more.");
    const four = await card({
      merge: {
        ...merge,
        front_end_off: ["acme/widgets", "acme/gadgets", "acme/sprockets", "acme/parts"],
      },
    });
    expect(four).toContain("You merge: front-end changes in widgets, gadgets and 2 more.");
  });

  it("says a chosen project's front-end changes wait only while its choice is off", async () => {
    const waiting = await card({
      merge: { ...merge, front_end_off: ["acme/widgets"] },
      project: off,
    });
    expect(waiting).toContain("<li>You merge: front-end changes.</li>");
    const merging = await card({
      merge: { ...merge, front_end_off: ["acme/gadgets"] },
      project: off,
    });
    expect(merging).not.toContain("You merge: front-end changes");
  });

  it("keeps the generic wait line while the settings cannot be read", async () => {
    const unread = { ...merge, effective: false, reason: "switch-unread" };
    expect(await card({ merge: unread })).toContain("<li>You merge: front-end changes.</li>");
    expect(await card({ merge: unread, project: off })).toContain(
      "<li>You merge: front-end changes.</li>",
    );
  });

  it("uses owner/name when two waiting projects share a bare name", async () => {
    const markup = await card({
      merge: {
        ...merge,
        front_end_off: ["acme/widgets", "other/widgets", "acme/gadgets"],
      },
    });
    expect(markup).toContain(
      "You merge: front-end changes in acme/widgets, other/widgets and 1 more.",
    );
  });

  it("links to Configuration, with the chosen project's own settings open", async () => {
    const pill = (markup: string) => /<a [^>]*>/.exec(markup)?.[0] ?? "";
    const pooled = pill(await card());
    expect(pooled).toContain('href="/config"');
    expect(pooled).toContain('aria-label="Auto-merge settings"');
    const chosen = pill(await card({ project: on }));
    expect(chosen).toContain('href="/config?project=acme%2Fwidgets"');
    expect(chosen).toContain('aria-label="Auto-merge settings for widgets"');
  });
});
