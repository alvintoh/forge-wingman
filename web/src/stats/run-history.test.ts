import { describe, expect, it } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { RunHistoryView } from "./run-history";
import type { RunSuccess } from "./run-success";
import { RunSuccessCard, RunSuccessCardView } from "./run-success-card";
import type { Read } from "./use-read";

const KINDS = ["merged", "pr-open", "failed", "merged"] as const;

// runs is that many settled runs, oldest first, cycling through the kinds.
function runs(count: number, repo = "acme/widgets") {
  return Array.from({ length: count }, (_, i) => ({
    run: `run-${i}`,
    ticket: `T-${i}`,
    repo,
    kind: KINDS[i % KINDS.length],
    words: `words ${i}`,
  }));
}

type History = Parameters<typeof RunHistoryView>[0]["read"];

function ready(body: ReturnType<typeof runs>): History {
  return { status: "ready", body: { runs: body }, url: "/api/run-history" };
}

function draw(body: ReturnType<typeof runs>, name: string | null = null): string {
  return renderToStaticMarkup(createElement(RunHistoryView, { read: ready(body), name }));
}

function drawRead(read: History): string {
  return renderToStaticMarkup(createElement(RunHistoryView, { read }));
}

// project30 is a chosen project's last 30 runs as the drawing counts them: 24 merged, 6 failed.
function project30() {
  return runs(30, "alvintoh/forge-wingman").map((run, i) => ({
    ...run,
    kind: i % 5 === 2 ? "failed" : "merged",
  }));
}

function strip(markup: string): string {
  return markup.match(/<ol [^>]*>.*?<\/ol>/)?.[0] ?? "";
}

describe("RunHistoryView runs", () => {
  it("has thirty tracks for thirty runs", () => {
    const markup = strip(draw(runs(30)));
    expect(markup).toContain("grid-template-columns:repeat(30, minmax(0, 16px))");
    expect(markup.match(/<li /g)).toHaveLength(30);
  });

  it("draws a single run as one bar", () => {
    expect(strip(draw(runs(1))).match(/<li /g)).toHaveLength(1);
  });

  it("lays the bars on a grid with a 2px gap and the strip's 20px height", () => {
    const markup = strip(draw(runs(2)));
    expect(markup).toMatch(/<ol [^>]*class="[^"]*\bgrid\b[^"]*\bgap-x-\[2px\]/);
    expect(markup).toMatch(/<li [^>]*class="[^"]*\bh-5\b/);
  });

  it("keeps thirty tracks for three runs, so they take the first slots", () => {
    const markup = strip(draw(runs(3)));
    expect(markup).toContain("grid-template-columns:repeat(30, minmax(0, 16px))");
    expect(markup.match(/<li /g)).toHaveLength(3);
  });

  it("captions and counts nineteen runs in thirty tracks", () => {
    const markup = draw(runs(19));
    expect(markup).toContain("Last 19 runs</h2>");
    expect(strip(markup)).toContain("grid-template-columns:repeat(30, minmax(0, 16px))");
    expect(strip(markup).match(/<li /g)).toHaveLength(19);
    expect(markup).toContain(">9 merged<");
  });

  it("draws a twenty-run history in the first twenty of thirty tracks", () => {
    const markup = draw(runs(20));
    expect(markup).toContain("Last 20 runs</h2>");
    expect(strip(markup)).toContain("grid-template-columns:repeat(30, minmax(0, 16px))");
    expect(strip(markup).match(/<li /g)).toHaveLength(20);
  });

  it("spreads the free width between the bars rather than stretching them", () => {
    expect(strip(draw(runs(30)))).toMatch(/<ol [^>]*class="[^"]*\bjustify-between\b/);
  });

  it("draws the runs in the order served, each read out with its ticket and words", () => {
    const words = [...draw(runs(4)).matchAll(/<span class="sr-only">([^<]*)<\/span>/g)].map(
      (m) => m[1],
    );
    expect(words).toEqual(["T-0: words 0", "T-1: words 1", "T-2: words 2", "T-3: words 3"]);
  });
});

describe("RunHistoryView around the runs", () => {
  it("holds the strip's height on every state line", () => {
    const lines = [
      drawRead({ status: "loading" }),
      drawRead({ status: "error", url: "/api/run-history" }),
      draw([]),
      draw([], "parallax"),
    ];
    for (const markup of lines) {
      expect(markup.match(/<p [^>]*class="[^"]*\bmin-h-5\b/g)).toHaveLength(1);
    }
  });

  it("captions the count and counts the merged runs", () => {
    const markup = draw(runs(4));
    expect(markup).toContain("Last 4 runs");
    expect(markup).toContain(">2 merged<");
  });

  it("captions a chosen project's runs with its name and counts its merged runs off the bars", () => {
    const markup = draw(project30(), "forge-wingman");
    expect(markup).toContain("Last 30 runs, forge-wingman</h2>");
    expect(markup).toContain(">24 merged<");
    expect(strip(markup).match(/<li /g)).toHaveLength(30);
  });

  it("says no run has settled when the history is empty, with no strip", () => {
    const markup = draw([]);
    expect(markup).toContain("No run has settled yet.");
    expect(strip(markup)).toBe("");
  });

  it("names the legend's kinds in the loading state", () => {
    const loading = drawRead({ status: "loading" });
    expect(loading).toContain("Reading the run history…");
    expect(loading).toContain("merged");
    expect(loading).toContain("removed by you");
  });

  it("sets the legend in the 12px size with a 10 by 16 swatch for each colour", () => {
    const legend = draw(runs(4)).match(/<ul aria-label="Run kinds" class="([^"]*)">(.*?)<\/ul>/);
    expect(legend?.[1].split(" ")).toContain("text-cap");
    expect(legend?.[1].split(" ")).not.toContain("text-micro");
    expect(legend?.[1].split(" ")).toContain("leading-snug");
    expect(legend?.[1].split(" ")).toContain("gap-x-4");
    expect(legend?.[1].split(" ")).toContain("gap-y-1");
    const swatches = legend?.[2].match(/<span aria-hidden="true" class="[^"]*\bh-4 w-2\.5\b/g);
    expect(swatches).toHaveLength(legend?.[2].match(/<li /g)?.length ?? -1);
  });

  it("says the history could not be read, with no count or strip", () => {
    const markup = drawRead({ status: "error", url: "/api/run-history" });
    expect(markup).toContain("The run history could not be read.");
    expect(markup).toContain("Run history</h2>");
    expect(markup).not.toContain("merged</p>");
    expect(strip(markup)).toBe("");
  });

  it("captions one run as Last run", () => {
    expect(draw(runs(1))).toContain("Last run</h2>");
  });

  it("says no run for a chosen project with none, with no strip", () => {
    const markup = draw([], "parallax");
    expect(markup).toContain("No run for parallax yet.");
    expect(markup).not.toContain("No run has settled yet.");
    expect(markup).toContain("Run history</h2>");
    expect(strip(markup)).toBe("");
  });
});

const BELOW: RunSuccess = {
  recent: { passed: 24, runs: 30, rate: 24 / 30 },
  baseline: { passed: 88, runs: 100, rate: 0.88 },
  failure: { class: "agent-timeout", count: 4 },
};

const CARD_READS = {
  ready: { status: "ready", body: BELOW, url: "/api/run-success" },
  loading: { status: "loading" },
  error: { status: "error", url: "/api/run-success" },
} as const satisfies Record<string, Read<RunSuccess>>;

const CARD_WORDS = {
  ready: "Below target",
  loading: "Reading the run success…",
  error: "The run success could not be read.",
} as const satisfies Record<keyof typeof CARD_READS, string>;

function inCard(card: Read<RunSuccess>, history: History, name: string | null = null): string {
  return renderToStaticMarkup(
    createElement(
      RunSuccessCardView,
      { read: card, name },
      createElement(RunHistoryView, { read: history, name }),
    ),
  );
}

describe("the Run success card's runs section", () => {
  it("is the card's last section, under a hairline rule", () => {
    const markup = inCard(CARD_READS.ready, ready(runs(20)));
    expect(markup).toMatch(
      /<section aria-labelledby="run-history-title" class="[^"]*\bborder-t\b[^"]*\bborder-hair\b/,
    );
    expect(markup.indexOf('id="run-success-title"')).toBeLessThan(
      markup.indexOf('aria-labelledby="run-history-title"'),
    );
    expect(markup.endsWith("</ul></section></section>")).toBe(true);
  });

  it("is drawn by the card itself, with no block of its own beside it", () => {
    const markup = renderToStaticMarkup(
      createElement(RunSuccessCard, { project: null, name: null }),
    );
    expect(markup).toContain('aria-labelledby="run-history-title"');
    expect(markup.endsWith("</ul></section></section>")).toBe(true);
  });

  it("names the card for Run success and the section by its caption", () => {
    const markup = inCard(CARD_READS.ready, ready(runs(4)));
    expect(markup).toContain('<section aria-labelledby="run-success-title"');
    expect(markup).toContain('<h2 id="run-success-title"');
    expect(markup).toContain('<h2 id="run-history-title"');
    expect(markup).toContain("Last 4 runs</h2>");
  });

  it.each(["ready", "loading", "error"] as const)(
    "draws its own runs while the card is %s",
    (state) => {
      const markup = inCard(CARD_READS[state], ready(runs(4)));
      expect(markup).toContain(CARD_WORDS[state]);
      expect(strip(markup).match(/<li /g)).toHaveLength(4);
    },
  );

  it.each([
    ["loading", { status: "loading" }, "Reading the run history…"],
    ["error", { status: "error", url: "/api/run-history" }, "The run history could not be read."],
    ["empty", ready([]), "No run has settled yet."],
  ] as const)("says its own %s while the card is read", (_, history, words) => {
    const markup = inCard(CARD_READS.ready, history);
    expect(markup).toContain("Below target");
    expect(markup).toContain(words);
  });

  it("draws only the runs that exist beside a card with too few for a rate", () => {
    const few: Read<RunSuccess> = {
      status: "ready",
      body: {
        recent: { passed: 6, runs: 7, rate: null },
        baseline: { passed: 7, runs: 7, rate: null },
      },
      url: "/api/run-success",
    };
    const markup = inCard(few, ready(runs(7)));
    expect(markup).toContain("Only 7 runs so far; 20 needed for a rate");
    expect(markup).toContain("Last 7 runs</h2>");
    expect(strip(markup).match(/<li /g)).toHaveLength(7);
  });

  it("counts a chosen project's own runs in the figure and the strip, with no scope tag", () => {
    const markup = inCard(CARD_READS.ready, ready(project30()), "forge-wingman");
    expect(markup).not.toContain("all projects");
    expect(markup).toContain("80%");
    expect(markup).toContain("Last 30 runs: 24 of 30 passed");
    expect(markup).toContain("Last 30 runs, forge-wingman</h2>");
    expect(markup).toContain(">24 merged<");
  });

  it("says a chosen project with no runs has too few, in the head and in the strip", () => {
    const none: Read<RunSuccess> = {
      status: "ready",
      body: {
        recent: { passed: 0, runs: 0, rate: null },
        baseline: { passed: 0, runs: 0, rate: null },
      },
      url: "/api/run-success?repo=alvintoh%2Fparallax",
    };
    const markup = inCard(none, ready([]), "parallax");
    expect(markup).toContain("Too few runs");
    expect(markup).toContain("No run for parallax yet; 20 needed for a rate");
    expect(markup).toContain("No run for parallax yet.");
    // The loading head is kept, unseen, so the runs section and the cards under it stay put.
    expect(markup).toContain('aria-hidden="true" class="invisible');
    expect(inCard(none, ready([]))).not.toContain('aria-hidden="true" class="invisible');
  });
});
