import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { MergeStatusCard } from "./status-card";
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
async function card(tagged = false): Promise<string> {
  const root = createRootRoute({
    component: () => <MergeStatusCard merge={merge} tagged={tagged} />,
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
    expect(markup).not.toContain("all projects");
  });

  it("tags the caption row as every project's while a project is chosen", async () => {
    expect(await card(true)).toMatch(
      /auto-merge<\/h2><p class="[^"]*\btext-muted\b[^"]*">all projects<\/p>/,
    );
  });

  it("says who merges what as drawn", async () => {
    const markup = await card();
    expect(markup).toContain("Merges itself: any size, including open review findings.");
    expect(markup).toContain("You merge: front-end changes.");
  });
});
