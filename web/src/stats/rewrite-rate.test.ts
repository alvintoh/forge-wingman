import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import autonomy from "../../fixtures/autonomy.json";
import { isAutonomy } from "../autonomy/guard";
import { RewriteRateView } from "./rewrite-rate";
import type { StatsAutonomy } from "./rewrite-line";

// scoped is the fixture as a chosen project's read answers it: its own rate and its own PRs.
function scoped(prs: unknown[] | null): StatsAutonomy {
  if (!isAutonomy(autonomy)) {
    throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
  }
  return {
    ...autonomy,
    rewrite: prs === null ? autonomy.rewrite : { ...autonomy.rewrite, prs },
    repo_rate: { rate_value: "8.9%", window: 30, rate_reason: "on" },
  };
}

function drawScoped(body: StatsAutonomy, name: string): string {
  const url = "/api/autonomy?repo=acme%2Fwidgets";
  return renderToStaticMarkup(
    createElement(RewriteRateView, { read: { status: "ready", body, url }, name }),
  );
}

describe("RewriteRateView", () => {
  it("draws the pooled rate with no scope line", () => {
    if (!isAutonomy(autonomy)) {
      throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
    }
    const markup = renderToStaticMarkup(
      createElement(RewriteRateView, {
        read: { status: "ready", body: autonomy, url: "/api/autonomy" },
      }),
    );
    expect(markup).toContain(
      "Rewrite rate over the trailing 30 merged PRs is 12.2%; guideline 20%",
    );
    expect(markup).not.toContain("all projects");
  });

  it("draws a chosen project's own rate above the three phases' models", () => {
    const markup = drawScoped(scoped(null), "forge-wingman");
    expect(markup).toContain("Rewrite rate over the trailing 30 merged PRs is 8.9%; guideline 20%");
    expect(markup).not.toContain("12.2%; guideline");
    for (const phase of ["plan", "build", "review"]) {
      expect(markup).toContain(`>${phase}</h3>`);
    }
  });

  it("says a chosen project with no merged PR has none, with no key and no phase rows", () => {
    const markup = drawScoped(scoped([]), "parallax");
    expect(markup).toContain("No merged PR for parallax yet.");
    expect(markup).not.toContain("Median PR is");
    const seen = markup.replace(/<div aria-hidden="true" class="invisible">.*<\/div>/, "");
    expect(seen).not.toContain("</h3>");
  });

  it("keeps the loading phase slots, unseen, under a chosen project with no merged PR", () => {
    const markup = drawScoped(scoped([]), "parallax");
    expect(markup).toMatch(
      /<div aria-hidden="true" class="invisible"><div class="[^"]*\bborder-t\b/,
    );
  });

  it("holds no slots under a project's models or every project's", () => {
    expect(drawScoped(scoped(null), "forge-wingman")).not.toContain('class="invisible"');
    const pooled = renderToStaticMarkup(
      createElement(RewriteRateView, {
        read: { status: "ready", body: scoped(null), url: "/api/autonomy" },
      }),
    );
    expect(pooled).not.toContain('class="invisible"');
  });
});
