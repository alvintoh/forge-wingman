import { describe, expect, it } from "bun:test";
import { readFileSync } from "node:fs";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { createElement } from "react";
import { renderToStaticMarkup, renderToString } from "react-dom/server";
import { isRunning, type RemovalStanding, type RemovedRun, type RunningRun } from "./run";
import type { RunningState } from "./read";
import type { GitHubMinutesPause } from "./minutes";
import { RunningList, RunningSection } from "./section";

const NOW = Date.UTC(2026, 2, 1, 12, 0, 0);

function run(ticket: string, minutes: number, limit: number, progress?: unknown): RunningRun {
  return {
    run: `run-${ticket}`,
    attempt: 2,
    ticket,
    repo: "acme/widgets",
    stage: "building",
    claimed_at: new Date(NOW - minutes * 60_000).toISOString(),
    title: "",
    limit_minutes: limit,
    ...(progress === undefined ? {} : { progress }),
  };
}

// linked is a run with both addresses, an empty string standing for one the endpoint has none for.
function linked(ticketUrl: string, stageRunUrl: string): RunningRun {
  return {
    ...run("DEMO-74", 5, 90),
    ticket_url: ticketUrl,
    stage_run_url: stageRunUrl,
  };
}

const TICKET_URL = "https://linear.app/acme/issue/DEMO-74";
const RUN_URL = "https://github.com/acme/widgets/actions/runs/7";

type Link = { attrs: string; html: string };

// links reads every anchor the markup draws.
function links(markup: string): Link[] {
  return [...markup.matchAll(/<a ([^>]*)>(.*?)<\/a>/g)].map((m) => ({ attrs: m[1], html: m[2] }));
}

function linkNamed(markup: string, name: string): Link | undefined {
  return links(markup).find((link) => attr(link.attrs, "aria-label") === name);
}

// draw draws the runs' rows, every one with its removal standing as given.
function draw(runs: RunningRun[], count = runs.length, standing?: RemovalStanding): string {
  return renderToStaticMarkup(
    createElement(RunningList, {
      runs,
      count,
      now: NOW,
      named: false,
      projects: [],
      removal: { standingOf: () => standing, ask: () => {}, again: () => {} },
    }),
  );
}

type Caption = { title: string; classes: string; html: string };

// attr reads one attribute off a tag's attribute text, whatever order React wrote them in.
function attr(attrs: string, name: string): string | undefined {
  return new RegExp(`(?:^|\\s)${name}="([^"]*)"`).exec(attrs)?.[1];
}

// captions reads every caption paragraph: a <p> carrying a title and the text-cap class.
function captions(markup: string): Caption[] {
  return [...markup.matchAll(/<p ([^>]*)>(.*?)<\/p>/g)].flatMap((m) => {
    const title = attr(m[1], "title");
    const classes = attr(m[1], "class");
    return title !== undefined && classes?.includes("text-cap")
      ? [{ title, classes, html: m[2] }]
      : [];
  });
}

type Cell = { classes: string; width: number; text: string };

function fills(markup: string): string[] {
  return [...markup.matchAll(/<div class="(h-full[^"]*)" style="width:\d+%">/g)].map((m) => m[1]);
}

function figures(markup: string): Cell[] {
  return [
    ...markup.matchAll(
      /<span class="([^"]*text-label[^"]*)" style="width:(\d+)ch">([^<]*)<\/span>/g,
    ),
  ].map((m) => ({ classes: m[1], width: Number(m[2]), text: m[3] }));
}

function times(markup: string): Cell[] {
  return [
    ...markup.matchAll(/<span class="([^"]*text-cap[^"]*)" style="width:(\d+)ch">([^<]*)<\/span>/g),
  ].map((m) => ({ classes: m[1], width: Number(m[2]), text: m[3] }));
}

describe("RunningList fill", () => {
  it("is accent at 79 percent and defer from 80", () => {
    const [at79, at80] = fills(draw([run("A", 79, 100), run("B", 80, 100)]));
    expect(at79).toContain("bg-accent");
    expect(at79).not.toContain("bg-defer");
    expect(at80).toContain("bg-defer");
    expect(at80).not.toContain("bg-accent");
  });

  it("holds a minimum width only once the run has used a percent", () => {
    const [empty, started] = fills(draw([run("A", 0, 100), run("B", 1, 100)]));
    expect(empty).not.toContain("min-w-0.5");
    expect(started).toContain("min-w-0.5");
  });
});

describe("RunningList figure", () => {
  it("is defer text only past the limit", () => {
    const [atLimit, past] = figures(draw([run("A", 90, 90), run("B", 91, 90)]));
    expect(atLimit.classes).toContain("text-ink");
    expect(atLimit.classes).not.toContain("text-defer");
    expect(past.classes).toContain("text-defer");
    expect(past.classes).not.toContain("text-ink");
  });

  it("is drawn right-aligned until the row has been measured", () => {
    const [figure] = figures(draw([run("A", 5, 90)]));
    expect(figure.classes).toContain("text-right");
    expect(figure.classes).not.toContain("text-left");
  });
});

describe("RunningList columns", () => {
  it("sizes every row's figure and time cells alike, from the widest run", () => {
    const markup = draw([run("A", 12, 90), run("B", 113, 90)]);
    expect(figures(markup).map((cell) => cell.width)).toEqual([12, 12]);
    expect(times(markup).map((cell) => cell.width)).toEqual([11, 11]);
  });

  it("sizes the drawn rows from the runs folded away too", () => {
    const markup = draw([run("A", 12, 90), run("B", 113, 90)], 1);
    expect(figures(markup)).toHaveLength(1);
    expect(figures(markup)[0].text).toBe("13%");
    expect(figures(markup)[0].width).toBe(12);
    expect(times(markup)[0].width).toBe(11);
  });
});

describe("RunningList line", () => {
  it("lets the bar take the free room and holds the drawn column and stack gaps", () => {
    const markup = draw([run("A", 5, 90)]);
    expect(markup).toContain("grow-10000 basis-24");
    expect(markup).toContain("gap-x-3 gap-y-2");
  });
});

describe("RunningList caption", () => {
  it("draws one caption under each bar with the newest report's counts and age", () => {
    const markup = draw([
      run("A", 5, 90, { phase: "build", steps: 14, lines: 128, age_seconds: 126 }),
      run("B", 6, 90, { phase: "", steps: 3, lines: 0, age_seconds: 30 }),
      run("C", 7, 90, null),
    ]);
    expect(captions(markup).map((c) => c.html.replace(/<[^>]*>/g, ""))).toEqual([
      "Step 14 · 128 lines · 2m ago",
      "Step 3 · 0 lines · just now",
      "No progress yet",
    ]);
  });

  it("colours a stale age defer and leaves a recent one plain", () => {
    const [stale, fresh] = captions(
      draw([
        run("A", 5, 90, { phase: "build", steps: 12, lines: 40, age_seconds: 1260 }),
        run("B", 6, 90, { phase: "build", steps: 14, lines: 128, age_seconds: 126 }),
      ]),
    );
    expect(stale.html).toContain('<span class="text-defer">no update for 21m</span>');
    expect(fresh.html).not.toContain("text-defer");
  });

  it("reads a malformed report as no progress and keeps the other rows", () => {
    const markup = draw([
      run("A", 5, 90, { phase: "build", steps: 14, lines: 128, age_seconds: 126 }),
      run("B", 6, 90, { phase: "build", steps: "12", lines: 40, age_seconds: 60 }),
      run("C", 7, 90, { phase: "build", steps: 7, lines: 0, age_seconds: 140 }),
    ]);
    expect(captions(markup).map((c) => c.title)).toEqual([
      "Step 14 · 128 lines · 2m ago",
      "No progress yet",
      "Step 7 · 0 lines · 2m ago",
    ]);
  });

  it("cuts the caption at one line and titles it with the full words", () => {
    const [only] = captions(
      draw([run("A", 5, 90, { phase: "build", steps: 41, lines: 286, age_seconds: 95 })]),
    );
    expect(only.classes).toContain("truncate");
    expect(only.title).toBe("Step 41 · 286 lines · 1m ago");
  });
});

// drawSection renders the section inside a router, since it reads the project filter from the URL.
async function drawSection(
  state: Partial<RunningState>,
  pauses: GitHubMinutesPause[] = [],
): Promise<string> {
  const section = createElement(RunningSection, {
    read: {
      state: {
        status: "ready",
        runs: [],
        removed: [],
        readAt: NOW,
        askedAt: NOW,
        stale: false,
        ...state,
      },
      fetching: false,
      refresh: () => {},
      retry: () => {},
      standingOf: () => undefined,
      remove: () => Promise.resolve(),
    },
    minutes: { status: "ready", body: { pauses }, url: "/api/github-minutes" },
    projects: { status: "loading", total: 0, projects: [], readAt: 0, stale: false },
    refresh: { readAt: 0, stale: false, fetching: true, now: 0, ask: () => {} },
    className: "",
  });
  const root = createRootRoute({ component: () => section });
  const router = createRouter({ routeTree: root, history: createMemoryHistory() });
  await router.load();
  return renderToString(createElement(RouterProvider, { router }));
}

describe("RunningSection during a pause of private builds", () => {
  it.each([
    ["nothing running", [], "Nothing running"],
    ["a build running", [run("ACM-44", 5, 90)], "ACM-44"],
  ])("draws the pause as the card's first row, with %s", async (_name, runs, under) => {
    const markup = await drawSection({ runs }, [
      { account: "octo", reason: "", until: "2026-11-01T00:00:00Z" },
    ]);
    expect(markup).toMatch(/card-frame[^>]*><div role="status"[^>]*><p[^>]*>Private builds paused/);
    expect(markup.indexOf("Private builds paused")).toBeLessThan(markup.indexOf(under));
  });
});

describe("RunningSection loading", () => {
  it("holds the caption slot under every skeleton bar", async () => {
    const markup = await drawSection({ status: "loading" });
    const slots = markup.match(/<span class="mt-1 block h-4 w-40 rounded-tag bg-track"><\/span>/g);
    expect(slots).toHaveLength(3);
  });
});

describe("RunningSection removed runs", () => {
  const gone = (over: Partial<RemovedRun> = {}): RemovedRun => ({
    ticket: "ACM-41",
    repo: "acme/widgets",
    kept: false,
    ...over,
  });

  it("names a removed run under the heading, over the card", async () => {
    const markup = await drawSection({ removed: [gone()] });
    const at = markup.indexOf("ACM-41 was removed. Its ticket is on hold.");
    expect(at).toBeGreaterThan(markup.indexOf("</h2>"));
    expect(at).toBeLessThan(markup.indexOf("Nothing running"));
  });

  it("says a run that already had a result keeps it", async () => {
    const markup = await drawSection({ removed: [gone({ kept: true })] });
    expect(markup).toContain(
      "ACM-41 already had a result, so that is kept. Its ticket is on hold.",
    );
    expect(markup).not.toContain("was removed");
  });

  it("holds the line's status region with nothing removed, so the next one is heard", async () => {
    expect(await drawSection({})).toContain('<div role="status" class="text-cap');
  });
});

describe("RunningList ticket link", () => {
  it("opens the Linear issue in a new tab, in the accent and underlined, named for the ticket", () => {
    const link = linkNamed(draw([linked(TICKET_URL, "")]), "Open DEMO-74 in Linear");
    expect(link).toBeDefined();
    expect(attr(link?.attrs ?? "", "href")).toBe(TICKET_URL);
    expect(attr(link?.attrs ?? "", "target")).toBe("_blank");
    expect(attr(link?.attrs ?? "", "rel")).toBe("noopener noreferrer");
    expect(link?.html).toMatch(/<span class="[^"]*text-accent underline[^"]*">DEMO-74<\/span>/);
  });

  it("draws the plain id with no link where the row has no address", () => {
    const markup = draw([linked("", "")]);
    expect(links(markup)).toHaveLength(0);
    expect(markup).toMatch(/<span class="[^"]*text-ink2">DEMO-74<\/span>/);
  });
});

describe("RunningList stage link", () => {
  it("opens the stage's Actions run in a new tab, named for the served stage word", () => {
    const link = linkNamed(draw([linked("", RUN_URL)]), "Open the building run on GitHub");
    expect(link).toBeDefined();
    expect(attr(link?.attrs ?? "", "href")).toBe(RUN_URL);
    expect(attr(link?.attrs ?? "", "target")).toBe("_blank");
    expect(attr(link?.attrs ?? "", "rel")).toBe("noopener noreferrer");
    expect(link?.html).toMatch(
      /BUILDING<svg aria-hidden="true"[^>]*><path d="M0 8L8 0M2.5 0H8V5.5"/,
    );
  });

  it("names the run by whatever stage word is served", () => {
    const planning = { ...linked("", RUN_URL), stage: "planning" };
    expect(linkNamed(draw([planning]), "Open the planning run on GitHub")).toBeDefined();
  });

  it("draws the plain chip, with no arrow and no focus, where the row has no address", () => {
    const markup = draw([linked(TICKET_URL, "")]);
    expect(links(markup)).toHaveLength(1);
    expect(markup).not.toContain("M0 8L8 0");
    expect(markup).toMatch(/<span class="[^"]*rounded-full bg-accent[^"]*">BUILDING<\/span>/);
    expect(markup).not.toContain("tabindex");
  });
});

describe("RunningList link targets", () => {
  it("gives each link a 44px area centred on it and rings the visible part, not the area", () => {
    const markup = draw([linked(TICKET_URL, RUN_URL)]);
    const drawn = links(markup);
    expect(drawn).toHaveLength(2);
    for (const link of drawn) {
      const classes = attr(link.attrs, "class") ?? "";
      expect(classes).toContain("focus-visible:outline-none!");
      expect(classes).toContain(
        "before:absolute before:top-1/2 before:left-1/2 before:h-11 before:w-full before:min-w-11 before:-translate-x-1/2 before:-translate-y-1/2",
      );
      expect(link.html).toMatch(
        /^<span class="[^"]*group-focus-visible:outline-3 group-focus-visible:outline-offset-2 group-focus-visible:outline-accent/,
      );
    }
  });

  it("holds the title 6px under the meta line, so a 44px area centred on the chip clears its capitals", () => {
    expect(draw([linked(TICKET_URL, RUN_URL)])).toContain('<p class="mt-2 truncate text-body');
  });

  it("leaves the row itself no link", () => {
    const markup = draw([linked(TICKET_URL, RUN_URL)]);
    expect(markup).toMatch(/^<ul><li class="[^"]*"><div /);
    expect(markup).not.toMatch(/<a [^>]*>(?:(?!<\/a>).)*<p /);
  });
});

describe("RunningList removal", () => {
  const BIN = 'aria-label="Remove DEMO-74"';
  const NOT_REMOVED = "Not removed. The build could not be stopped.";
  const both = linked(TICKET_URL, RUN_URL);

  it("draws a bin named and titled for the ticket, 32px in a 44px area", () => {
    const markup = draw([both]);
    const bin = markup.match(/<button [^>]*aria-label="Remove DEMO-74"[^>]*>.*?<\/button>/)?.[0];
    expect(bin).toContain('title="Remove DEMO-74"');
    expect(bin).toContain("size-8");
    expect(bin).toContain("before:-inset-1.5");
  });

  it("says Removing in the caption's place, without the bin and with both links", () => {
    const markup = draw([both], 1, "removing");
    expect(markup).toMatch(/<p role="status"[^>]*>Removing…<\/p>/);
    expect(markup).not.toContain(BIN);
    expect(captions(markup)).toEqual([]);
    expect(links(markup)).toHaveLength(2);
  });

  it("says a removal was not made, and offers it again in the bin's stead", () => {
    const markup = draw([both], 1, "failed");
    expect(markup).toMatch(new RegExp(`<p role="alert"[^>]*>${NOT_REMOVED}</p>`));
    expect(markup).toMatch(/<button [^>]*aria-label="Try again to remove DEMO-74"/);
    expect(markup).not.toContain(BIN);
    expect(links(markup)).toHaveLength(2);
  });
});

describe("RunningList fixture", () => {
  it("links both on DEMO-242 and DEMO-240, and only the ticket on DEMO-243", () => {
    const body: unknown = JSON.parse(
      readFileSync(new URL("../../fixtures/running.json", import.meta.url), "utf8"),
    );
    if (!isRunning(body)) {
      throw new Error("the running fixture does not parse");
    }
    const named = (ticket: string) => {
      const row = body.runs.find((r) => r.ticket === ticket);
      if (row === undefined) {
        throw new Error(`the fixture has no ${ticket}`);
      }
      return draw([row]);
    };
    for (const ticket of ["DEMO-242", "DEMO-240"]) {
      const markup = named(ticket);
      expect(linkNamed(markup, `Open ${ticket} in Linear`)).toBeDefined();
      expect(linkNamed(markup, "Open the building run on GitHub")).toBeDefined();
    }
    const plainRun = named("DEMO-243");
    expect(linkNamed(plainRun, "Open DEMO-243 in Linear")).toBeDefined();
    expect(links(plainRun)).toHaveLength(1);
  });
});
