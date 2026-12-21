import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { MergeStatusCard, type MergeStatusCardProps } from "./status-card";
import type { MergeState } from "./types";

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

describe("MergeStatusCard", () => {
  it("states the pooled rate with no all-projects label", async () => {
    const markup = await card();
    expect(markup).toContain(
      "On: 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
    );
    expect(markup).not.toContain('<h2 id="autonomy-all-projects"');
  });

  it("keeps the pooled line in the sizer when a project's own line is shown", async () => {
    const markup = await card({
      project: {
        name: "widgets",
        tile: {
          prs: [],
          asked: 30,
          agent_lines: 10,
          owner_lines: 1,
          rate: "7.5%",
          rate_value: 0.075,
          previous_rate_value: null,
          trend: "flat",
        },
      },
    });
    const sizers = markup.split('aria-hidden="true"').slice(1);
    expect(
      sizers.some((s) => s.includes("On: 12.2% rewrite rate over the last 30 merged PRs")),
    ).toBe(true);
    expect(sizers.some((s) => s.includes("WWWWWWWWWWWWWWWWWWWWWWWW"))).toBe(true);
  });

  it("says who merges what as drawn", async () => {
    const markup = await card();
    expect(markup).toContain("Merges itself: any size, including open review findings.");
    expect(markup).toContain("You merge: front-end changes.");
  });
});
