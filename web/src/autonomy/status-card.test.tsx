import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import type { Project } from "../project-list";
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
  front_end_off: [],
};

// The settings pill is a router Link, so the card renders inside a one-route memory router.
async function card(props: Partial<MergeStatusCardProps> = {}): Promise<string> {
  const root = createRootRoute({
    component: () => <MergeStatusCard merge={merge} projects={[]} {...props} />,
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

// lines is the card's list of who merges what.
function lines(markup: string): string[] {
  return [...markup.matchAll(/<li[^>]*>([^<]*)</g)].map((line) => line[1] ?? "");
}

function listed(repository: string): Project {
  return {
    repository,
    linear_project: repository,
    added_at: "2026-01-20T10:00:00Z",
    paused: false,
    reach: { status: "reachable" },
    snapshot: null,
    queue: { in_flight: 0, held: 0 },
  };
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
    expect(markup).not.toContain("You merge");
  });

  const WAITS = "You merge: front-end changes.";

  it.each([
    [["acme/widgets"], "widgets"],
    [["acme/gadgets", "acme/widgets"], "gadgets and widgets"],
    [["acme/gadgets", "acme/sprockets", "acme/widgets"], "gadgets, sprockets and 1 more"],
    [["acme/gadgets", "acme/parts", "acme/sprockets", "acme/widgets"], "gadgets, parts and 2 more"],
  ])("names the projects whose front-end changes wait: %j", async (front_end_off, names) => {
    const markup = await card({ merge: { ...merge, front_end_off } });
    expect(lines(markup)[1]).toBe(`You merge: front-end changes in ${names}.`);
  });

  it("names a waiting project in full while another listed one shares its name", async () => {
    const projects = ["acme/widgets", "other/widgets"].map(listed);
    const markup = await card({ merge: { ...merge, front_end_off: ["acme/widgets"] }, projects });
    expect(lines(markup)[1]).toBe("You merge: front-end changes in acme/widgets.");
  });

  it("says a chosen project's front-end changes wait only while its choice is off", async () => {
    const waiting = { ...merge, front_end_off: ["acme/widgets"] };
    expect(lines(await card({ merge: waiting, project: off }))[1]).toBe(WAITS);
    const other = { ...merge, front_end_off: ["acme/gadgets"] };
    expect(lines(await card({ merge: other, project: off }))).toHaveLength(1);
  });

  it("says front-end changes wait while the choices are unread", async () => {
    const unread = { ...merge, front_end_off: null };
    expect(lines(await card({ merge: unread }))[1]).toBe(WAITS);
    expect(lines(await card({ merge: unread, project: off }))[1]).toBe(WAITS);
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
