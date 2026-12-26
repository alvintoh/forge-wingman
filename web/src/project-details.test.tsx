import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { ProjectDetails } from "./project-details";
import type { PhaseSnapshot, Project, WaitingTicket } from "./project-list";
import { describe as viewOf } from "./project-view";

const LONG = "A very long title that has to wrap under the title and never under the ticket's id";

function waiting(over: Partial<WaitingTicket>): WaitingTicket {
  return {
    id: "FRG-601",
    title: "Export the run history",
    blocker_id: "FRG-166",
    blocker_title: "A blocker",
    reason: "running",
    stage: "building",
    phase: "",
    needs_me: false,
    ...over,
  };
}

const SNAPSHOT: PhaseSnapshot = {
  phases: [{ name: "Phase 1", done: 3, total: 5 }],
  current: "Phase 1",
  in_flight: [{ id: "FRG-9", title: "Add the table", stage: "building" }],
  queued: 4,
  queued_blocked: 1,
  eligible: [],
  eligible_blocked: 0,
  unreadable: false,
  reason: "",
  at: "2026-11-01T23:00:00Z",
};
const NOW = Date.parse("2026-11-02T00:00:00Z");

type Drawn = { snapshot?: Partial<PhaseSnapshot>; clear?: boolean; onOverview?: boolean };

function draw(
  rows: WaitingTicket[],
  { snapshot, clear = true, onOverview = true }: Drawn = {},
): string {
  const whole = { ...SNAPSHOT, waiting: rows, ...snapshot };
  const project: Project = {
    repository: "acme/widgets",
    linear_project: "P",
    added_at: "2026-10-01T00:00:00Z",
    paused: false,
    reach: { status: "reachable" },
    snapshot: whole,
    queue: { in_flight: whole.in_flight.length, held: 0 },
    clear_blockers: clear,
  };
  return renderToStaticMarkup(
    <ProjectDetails id="d" view={viewOf(project, NOW)} onOverview={onOverview} />,
  );
}

const text = (html: string) => html.replace(/<[^>]*>/g, "");

// Today's panel, byte for byte, as FRG-548's page drew it.
const TODAY =
  '<div id="d" class="mt-4 border-t border-hair pt-3"><div class="mb-3 text-cap text-ink2 @md:hidden"><p>3 of 5 tickets done</p><p>Added 32d ago</p></div><h4 class="font-mono text-label font-semibold text-ink2">IN FLIGHT NOW</h4><ul class="mt-2 flex flex-col gap-2"><li class="flex items-baseline gap-3 text-label"><span class="font-mono text-ink2">FRG-9</span><span class="min-w-0 flex-1 break-words text-ink">Add the table</span><span class="text-cap text-ink2">building</span></li></ul><p class="mt-3 text-cap text-ink2">4 queued, 1 of them wait on a blocker</p></div>';

describe("a project's details", () => {
  it("are today's panel with nothing waiting", () => {
    expect(draw([])).toBe(TODAY);
  });

  it("list what waits under In flight now, in its heading's style, then the queue", () => {
    const html = draw([waiting({})]);
    const heading = (words: string) =>
      new RegExp(`<h4 class="font-mono text-label font-semibold text-ink2[^"]*">${words}</h4>`);
    expect(html).toMatch(heading("WAITING ON A BLOCKER"));
    expect(html.search(heading("IN FLIGHT NOW"))).toBeLessThan(
      html.search(heading("WAITING ON A BLOCKER")),
    );
    expect(text(html)).toEndWith("FRG-601Export the run historyFRG-166 is building.4 queued");
  });

  it("open a row of mine with the blocker and needs you: in semibold ink, then the step", () => {
    const html = draw([
      waiting({ blocker_id: "FRG-614", blocker_title: LONG, reason: "by-hand", needs_me: true }),
    ]);
    expect(html).toContain(
      `<span class="font-semibold text-ink">FRG-614 needs you:</span> ${LONG.replace("'", "&#x27;")}</p>`,
    );
  });

  it("leave a row that is not mine unweighted and without needs you", () => {
    const html = draw([waiting({})]);
    expect(html).toContain('text-ink2">FRG-166 is building.</p>');
    expect(html).not.toContain("needs you");
  });

  it("word each row by the project's switch", () => {
    const row = waiting({ reason: "merged", needs_me: true });
    expect(text(draw([row], { clear: false }))).toContain(
      "FRG-166 needs you: it is merged. Mark it Done in Linear.",
    );
  });

  it("give both lists one id column, as wide as the longest id", () => {
    const html = draw([waiting({ id: "WIDGET-1001" })]);
    expect(html.split('style="width:11ch"')).toHaveLength(3);
    const longer = draw([waiting({})], {
      snapshot: { in_flight: [{ id: "WIDGET-20001", title: "t", stage: "building" }] },
    });
    expect(longer.split('style="width:12ch"')).toHaveLength(3);
  });

  it("wrap a long title and its reason inside the title's column", () => {
    const html = draw([waiting({ title: LONG })]);
    expect(html).toContain('<div class="min-w-0 flex-1 break-words">');
    // The id keeps its column beside it.
    expect(html).toContain('<span class="shrink-0 font-mono text-ink2" style="width:7ch">FRG-601<');
  });

  it("set waiting rows further apart than the rows in flight", () => {
    const [inFlight, waits] = [...draw([waiting({})]).matchAll(/<ul class="([^"]*)">/g)];
    expect(inFlight?.[1]).toBe("mt-2 flex flex-col gap-2");
    expect(waits?.[1]).toBe("mt-2 flex flex-col gap-3");
  });

  it("link no id and use no chip", () => {
    const html = draw([waiting({ reason: "merge", needs_me: true })]);
    expect(html).not.toContain("<a");
    expect(html).not.toContain("rounded");
  });

  it("say nothing is running for an idle project whose tickets wait", () => {
    const html = draw([waiting({})], { snapshot: { in_flight: [], queued: 0 } });
    expect(text(html)).toContain("Nothing is running.WAITING ON A BLOCKERFRG-601");
  });

  it.each([
    [
      "at every width on the Overview, whose row leaves it out",
      true,
      '<div class="mb-3 text-cap text-ink2"><p class="@md:hidden">3 of 5 tickets done</p><p>1 in flight, 4 queued</p><p class="@md:hidden">Added 32d ago</p></div>',
    ],
    [
      "only on a phone in the Projects window, whose wide row has it",
      false,
      '<div class="mb-3 text-cap text-ink2 @md:hidden"><p>3 of 5 tickets done</p><p>1 in flight, 4 queued</p><p>Added 32d ago</p></div>',
    ],
  ])("show the moved in flight line %s", (_, onOverview, block) => {
    expect(draw([waiting({})], { onOverview })).toContain(block);
  });

  it("say when a blocker nobody started starts, from the project's state", () => {
    const row = waiting({ reason: "not-started", needs_me: false });
    expect(draw([row])).toContain(">FRG-166 has not started yet. It starts by itself.<");
    const idle = { in_flight: [], queued: 0, eligible: ["FRG-7"] };
    expect(draw([row], { snapshot: idle })).toContain(
      ">FRG-166 has not started yet. It starts after START.<",
    );
  });
});
