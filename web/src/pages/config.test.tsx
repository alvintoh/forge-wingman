import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { ConcurrencySection } from "../config/concurrency-section";
import { ModelsSection } from "../config/models-section";
import { switchesOf } from "../config/project-switches";
import { EMPTY_FORM, formView, withStaged, withToggled } from "../config/save-state";
import { RunsAtOnceSection } from "../config/runs-at-once-section";
import { SwitchRow } from "../config/switch";
import { elementsOf, press } from "../element-tree";
import type { Project } from "../project-list";
import { SavePair, SettingsCard } from "./config";

const SAVED = {
  autoMerge: null,
  avoidPeak: null,
  models: null,
  runsAtOnce: null,
  reviewWip: null,
  pollMinutes: 15,
};

function noop() {}

describe("the Configuration card", () => {
  it("hands the Poll every control the interval the form shows", () => {
    const view = formView(SAVED, withStaged(EMPTY_FORM, "pollMinutes", 10, 15), false);
    const html = renderToStaticMarkup(
      <SettingsCard
        autonomy={{ status: "loading" }}
        projects={{ status: "loading", stale: false, rows: null, show: noop }}
        peak={{ status: "loading" }}
        runsAtOnce={{ status: "loading" }}
        config={{
          status: "ready",
          url: "/api/config",
          body: {
            phases: [],
            concurrency: { review_wip: 3, platform_cap: 20 },
            peak_windows: [],
            markers: {},
          },
        }}
        choice={{ status: "loading" }}
        runsPerRepo={{ status: "ready", url: "/api/runs-per-repo", body: { runs_per_repo: 5 } }}
        pollInterval={{ status: "ready", url: "/api/poll-interval", body: { poll_minutes: 15 } }}
        form={{
          ...view,
          saving: false,
          toggle: noop,
          setModel: noop,
          setRunsAtOnce: noop,
          setReviewWip: noop,
          setPollMinutes: noop,
        }}
      />,
    );
    expect(html).toMatch(/aria-checked="true"[^>]*data-minutes="10"/);
    expect(html).toMatch(/aria-checked="false"[^>]*data-minutes="15"/);
  });
});

describe("the SAVE pair", () => {
  function pair(changed: boolean, valid: boolean, saving = false): string {
    return renderToStaticMarkup(
      <SavePair form={{ changed, valid, saving }} statusId="status" onBack={noop} onSave={noop} />,
    );
  }

  it("keeps SAVE active only when a change is staged and every value is valid", () => {
    expect(pair(true, true)).toContain('aria-disabled="false"');
    expect(pair(false, true)).toContain('aria-disabled="true"');
    expect(pair(true, false)).toContain('aria-disabled="true"');
    expect(pair(true, true, true)).toContain('aria-disabled="true"');
  });

  it("makes BACK inactive only while the page saves", () => {
    expect(pair(true, true, true)).toMatch(/<button[^>]*disabled=""[^>]*><span[^>]*>BACK</);
    expect(pair(true, true)).not.toMatch(/<button[^>]*disabled=""[^>]*><span[^>]*>BACK</);
  });
});

const WIDGETS: Project = {
  repository: "acme/widgets",
  linear_project: "Widgets",
  added_at: "2026-01-20T10:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
  auto_merge: true,
  clear_blockers: true,
};
const GADGETS: Project = {
  ...WIDGETS,
  repository: "acme/gadgets",
  linear_project: "Gadgets",
  auto_merge: false,
};

const UNREAD = "The projects could not be read.";

// openPage is the page's card over the form it saves, with projects as the list read and the rows
// opened recorded.
function openPage(
  projects: Project[] | "loading" | "error",
  autoMerge: boolean | null = true,
  stale = false,
) {
  const saved = { ...SAVED, autoMerge };
  let form = EMPTY_FORM;
  const opened: string[] = [];

  function card() {
    return (
      <SettingsCard
        autonomy={{ status: "loading" }}
        projects={{
          stale,
          status: typeof projects === "string" ? projects : "ready",
          rows: typeof projects === "string" ? null : switchesOf(projects),
          show: (repository) => opened.push(repository),
        }}
        peak={{ status: "loading" }}
        runsAtOnce={{ status: "loading" }}
        config={{ status: "loading" }}
        choice={{ status: "loading" }}
        runsPerRepo={{ status: "loading" }}
        pollInterval={{ status: "ready", url: "/api/poll-interval", body: { poll_minutes: 15 } }}
        form={{
          ...formView(saved, form, false),
          saving: false,
          toggle: (setting) => {
            form = withToggled(form, saved, setting);
          },
          setModel: noop,
          setRunsAtOnce: noop,
          setReviewWip: noop,
          setPollMinutes: noop,
        }}
      />
    );
  }

  const hooked = [SwitchRow, ModelsSection, RunsAtOnceSection, ConcurrencySection];
  const html = () => renderToStaticMarkup(card());
  const section = () =>
    html().match(/<section aria-labelledby="config-projects".*?<\/section>/)?.[0] ?? "";
  return {
    html,
    section,
    opened,
    // Each row's words, as a screen reader hears its button.
    rows: () =>
      [...section().matchAll(/<button[^>]*>(.*?)<\/button>/g)].map(([, inside = ""]) =>
        inside.replace(/<[^>]*>/g, ""),
      ),
    press(name: string) {
      const row = elementsOf(card(), hooked).find(
        ({ type, props }) => type === "button" && props.id === `config-projects-${name}`,
      );
      if (row === undefined) {
        throw new Error(`no row for ${name}`);
      }
      press(row, "onClick");
    },
    flipAutoMerge() {
      const row = elementsOf(card(), hooked).find(
        ({ type, props }) => type === SwitchRow && props.name === "Auto-merge",
      );
      if (row === undefined) {
        throw new Error("no Auto-merge switch");
      }
      press(row, "onToggle");
    },
  };
}

describe("the Projects section", () => {
  it("sits directly under Auto-merge and draws one row per project, its saved settings in words", () => {
    const page = openPage([WIDGETS, GADGETS]);
    const headings = [...page.html().matchAll(/<h2[^>]*>([^<]*)</g)].map((m) => m[1]);
    expect(headings.slice(0, 3)).toEqual(["Auto-merge", "Projects", "Models"]);
    expect(page.section()).toContain(">Choose a project to change its settings.</p>");
    expect(page.rows()).toEqual([
      "widgets Auto-merge on, Auto-clear blockers and mark merged tickets Done on",
      "gadgets Auto-merge off, Auto-clear blockers and mark merged tickets Done on",
    ]);
    expect(page.section()).not.toContain('role="switch"');
  });

  it("opens a project's window from its row, which is one button and tall enough to press", () => {
    const page = openPage([WIDGETS, GADGETS]);
    expect(page.section().match(/<button[^>]*class="[^"]*\bmin-h-15\b/g)).toHaveLength(2);
    expect(page.section().match(/<button[^>]*aria-haspopup="dialog"/g)).toHaveLength(2);
    page.press("acme/gadgets");
    expect(page.opened).toEqual(["acme/gadgets"]);
  });

  it("says a project's own Auto-merge is held once the page's shows Off", () => {
    const page = openPage([WIDGETS, GADGETS]);
    page.flipAutoMerge();
    expect(page.rows()).toEqual([
      "widgets Auto-merge on (off above), Auto-clear blockers and mark merged tickets Done on",
      "gadgets Auto-merge off, Auto-clear blockers and mark merged tickets Done on",
    ]);
    // Not while the page's own value is unread.
    expect(openPage([WIDGETS], null).rows()).toEqual([
      "widgets Auto-merge on, Auto-clear blockers and mark merged tickets Done on",
    ]);
  });

  it("names two projects that share a name by their whole repository", () => {
    const twin = { ...GADGETS, repository: "other/widgets", clear_blockers: false };
    expect(openPage([WIDGETS, twin]).rows()).toEqual([
      "acme/widgets Auto-merge on, Auto-clear blockers and mark merged tickets Done on",
      "other/widgets Auto-merge off, Auto-clear blockers and mark merged tickets Done off",
    ]);
  });

  it("leaves out a setting the server does not say", () => {
    const { clear_blockers: _left, ...older } = WIDGETS;
    expect(openPage([older, { ...GADGETS, auto_merge: null }]).rows()).toEqual([
      "widgets Auto-merge on",
      "gadgets Auto-clear blockers and mark merged tickets Done on",
    ]);
  });

  it("says the rows are the last read once the list could not be read again", () => {
    const words = "The list could not be refreshed; showing the last read.";
    expect(openPage([WIDGETS], true, true).section()).toMatch(
      new RegExp(`<p role="status"[^>]*>${words}</p><ul>`),
    );
    expect(openPage([WIDGETS]).section()).not.toContain(words);
  });

  it("has a heading that can take focus, for a window whose row is gone", () => {
    expect(openPage([]).section()).toMatch(/<h2 id="config-projects" tabindex="-1"/i);
  });

  it("says no projects yet when none is listed", () => {
    expect(openPage([]).section()).toContain(">No projects yet.</p>");
    expect(openPage([WIDGETS]).section()).not.toContain("No projects yet.");
  });

  it.each([
    ["loading", 'role="status"', "Reading the projects…"],
    ["error", 'role="alert"', UNREAD],
  ] as const)("while %s, says so and draws no row", (state, role, words) => {
    const page = openPage(state);
    expect(page.section()).toMatch(new RegExp(`<p ${role}[^>]*>${words}</p>`));
    expect(page.section()).toContain(`aria-busy="${state === "loading"}"`);
    expect(page.section()).not.toContain("No projects yet.");
    expect(page.rows()).toEqual([]);
  });
});
