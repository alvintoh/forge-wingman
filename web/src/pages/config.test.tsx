import { afterEach, beforeEach, describe, expect, it, mock, spyOn } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { ConcurrencySection } from "../config/concurrency-section";
import { ModelsSection } from "../config/models-section";
import { switchesOf } from "../config/project-switches";
import {
  EMPTY_FORM,
  afterSave,
  changesMergeState,
  formView,
  saveForm,
  withStaged,
  withToggled,
} from "../config/save-state";
import { RunsAtOnceSection } from "../config/runs-at-once-section";
import { SwitchRow } from "../config/switch";
import { elementsOf, press } from "../element-tree";
import type { Project } from "../project-list";
import { SavePair, SettingsCard } from "./config";

const SAVED = {
  autoMerge: null,
  projects: null,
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
        projects="loading"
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
const NO_EFFECT = "No effect while Auto-merge above is off.";

type Post = { path: string; body: unknown };

/**
 * openPage is the page's card over the form it saves, with projects as the list read. A press goes
 * through the card's own handlers, and save posts what is staged as the page's SAVE does.
 */
function openPage(projects: Project[] | "loading" | "error", autoMerge: boolean | null = true) {
  const list = typeof projects === "string" ? null : switchesOf(projects);
  const saved = { ...SAVED, autoMerge, projects: list };
  let form = EMPTY_FORM;

  function card(saving = false) {
    return (
      <SettingsCard
        autonomy={{ status: "loading" }}
        projects={typeof projects === "string" ? projects : "ready"}
        peak={{ status: "loading" }}
        runsAtOnce={{ status: "loading" }}
        config={{ status: "loading" }}
        choice={{ status: "loading" }}
        runsPerRepo={{ status: "loading" }}
        pollInterval={{ status: "ready", url: "/api/poll-interval", body: { poll_minutes: 15 } }}
        form={{
          ...formView(saved, form, saving),
          saving,
          toggle: (setting) => {
            form = withToggled(form, saved, setting);
          },
          setModel: noop,
          setRunsAtOnce: noop,
          setReviewWip: noop,
          setPollMinutes: (minutes) => {
            form = withStaged(form, "pollMinutes", minutes, saved.pollMinutes);
          },
        }}
      />
    );
  }

  const hooked = [SwitchRow, ModelsSection, RunsAtOnceSection, ConcurrencySection];
  const html = () => renderToStaticMarkup(card());
  return {
    html,
    htmlWhileSaving: () => renderToStaticMarkup(card(true)),
    choosePoll(minutes: number) {
      const section = elementsOf(card(), hooked).find(({ type }) => type === ConcurrencySection);
      if (section === undefined) {
        throw new Error("no Concurrency section");
      }
      press(section, "onPollChoose", minutes);
    },
    // The Projects section alone.
    section: () =>
      html().match(/<section aria-labelledby="config-projects".*?<\/section>/)?.[0] ?? "",
    view: () => formView(saved, form, false),
    // Each switch drawn, by the name a screen reader hears, with whether it is on and its description.
    switches: () => switchesIn(html()),
    flip(groupId: string | undefined, name: string) {
      const row = elementsOf(card(), hooked).find(
        ({ type, props }) => type === SwitchRow && props.name === name && props.groupId === groupId,
      );
      if (row === undefined) {
        throw new Error(`no ${name} switch`);
      }
      press(row, "onToggle");
    },
    save: () =>
      saveForm(
        form.staged,
        (answer) => {
          form = afterSave(form, answer);
        },
        (change) => {
          form = change(form);
        },
        noop,
        formView(saved, form, false).saved.projects ?? [],
      ),
  };
}

function switchesIn(html: string): Record<string, { on: boolean; says: string | null }> {
  const textOf = (id: string) => {
    const at = html.indexOf(`id="${id}"`);
    return at < 0 ? "" : (/>([^<]*)</.exec(html.slice(at))?.[1] ?? "");
  };
  const wordsOf = (ids: string) => ids.split(" ").map(textOf).join(" ");
  return Object.fromEntries(
    [...html.matchAll(/<button[^>]*role="switch"[^>]*>/g)].map(([button]) => {
      const attr = (name: string) => new RegExp(` ${name}="([^"]*)"`).exec(button)?.[1];
      const says = attr("aria-describedby");
      return [
        wordsOf(attr("aria-labelledby") ?? ""),
        {
          on: attr("aria-checked") === "true",
          says: says === undefined ? null : wordsOf(says),
        },
      ];
    }),
  );
}

const WIDGETS_ID = "config-projects-acme/widgets";
const GADGETS_ID = "config-projects-acme/gadgets";

describe("the Projects section", () => {
  const realFetch = globalThis.fetch;
  let errors: ReturnType<typeof spyOn>;

  beforeEach(() => {
    errors = spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    globalThis.fetch = realFetch;
    errors.mockRestore();
  });

  // A server that saves each setting it is sent, except one whose post refuse names. alter changes
  // what it answers of a project it saved.
  function serving(
    projects: Project[],
    refuse: (post: Post) => boolean = () => false,
    alter: (post: Post) => Record<string, unknown> = () => ({}),
  ): Post[] {
    const posts: Post[] = [];
    const held = new Map(switchesOf(projects).map((project) => [project.repository, project]));
    globalThis.fetch = mock((path: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      posts.push({ path, body });
      if (refuse({ path, body })) {
        return Promise.resolve(new Response("no", { status: 500 }));
      }
      if (path === "/api/auto-merge") {
        return Promise.resolve(Response.json({ enabled: body.enabled }));
      }
      if (path === "/api/poll-interval") {
        return Promise.resolve(Response.json(body));
      }
      const { name: _name, ...project } = { name: "", ...held.get(body.repository), ...body };
      held.set(body.repository, project);
      return Promise.resolve(Response.json({ ...project, ...alter({ path, body }) }));
    }) as unknown as typeof fetch;
    return posts;
  }

  it("sits directly under Auto-merge and opens with what the two switches do", () => {
    const page = openPage([WIDGETS]);
    const headings = [...page.html().matchAll(/<h2[^>]*>([^<]*)</g)].map((m) => m[1]);
    expect(headings.slice(0, 3)).toEqual(["Auto-merge", "Projects", "Models"]);
    const sentences = [...page.section().matchAll(/<p[^>]*>([^<]*)<\/p>/g)].map((m) => m[1]);
    expect(sentences).toEqual([
      "Auto-merge lets a project&#x27;s own PRs merge themselves, while Auto-merge above is on.",
      "Clear blockers automatically also starts what a started ticket depends on, in any phase or none, and marks it Done once its PR is merged and nothing is left to check by hand. Off, both are yours to do.",
      "An open blocker is never skipped, and the run and budget limits still apply.",
    ]);
  });

  it("lists each project with both switches at the saved values, named with the project", () => {
    expect(openPage([WIDGETS, GADGETS]).switches()).toMatchObject({
      "widgets Auto-merge": { on: true },
      "widgets Clear blockers automatically": { on: true },
      "gadgets Auto-merge": { on: false },
      "gadgets Clear blockers automatically": { on: true },
    });
  });

  it("names two projects that share a name by their whole repository", () => {
    const twin = { ...GADGETS, repository: "other/widgets" };
    expect(Object.keys(openPage([WIDGETS, twin]).switches())).toEqual([
      "Auto-merge",
      "acme/widgets Auto-merge",
      "acme/widgets Clear blockers automatically",
      "other/widgets Auto-merge",
      "other/widgets Clear blockers automatically",
    ]);
  });

  it("says no projects yet when none is listed", () => {
    expect(openPage([]).section()).toContain(">No projects yet.</p>");
    expect(openPage([WIDGETS]).section()).not.toContain("No projects yet.");
  });

  it("keeps a switch's place empty while the server does not say its value", () => {
    const { clear_blockers: _left, ...older } = { ...WIDGETS, auto_merge: null };
    const page = openPage([older, GADGETS]);
    expect(Object.keys(page.switches())).toEqual([
      "Auto-merge",
      "gadgets Auto-merge",
      "gadgets Clear blockers automatically",
    ]);
    expect(
      page.section().match(/<span aria-hidden="true" class="[^"]*w-\[5.25rem\]/g),
    ).toHaveLength(2);
  });

  it("says a project's own switch has no effect once the main one is staged off", () => {
    const page = openPage([WIDGETS, GADGETS]);
    expect(page.html()).not.toContain(NO_EFFECT);
    page.flip(undefined, "Auto-merge");
    expect(page.view().changed).toBe(true);
    expect(page.switches()).toEqual({
      "Auto-merge": { on: false, says: expect.any(String) },
      "widgets Auto-merge": { on: true, says: NO_EFFECT },
      "widgets Clear blockers automatically": { on: true, says: null },
      "gadgets Auto-merge": { on: false, says: null },
      "gadgets Clear blockers automatically": { on: true, says: null },
    });
    expect(page.section()).not.toContain('disabled=""');
  });

  it("does not call the main switch off while it is unread", () => {
    expect(openPage([WIDGETS], null).html()).not.toContain(NO_EFFECT);
  });

  it("posts nothing for a flip until SAVE, and nothing at all once it is flipped back", async () => {
    const posts = serving([WIDGETS]);
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(page.switches()["widgets Clear blockers automatically"]?.on).toBe(false);
    expect(page.view().status).toBe("Change not saved yet.");
    expect(posts).toEqual([]);
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(page.view().status).toBe("No changes to save.");
    await page.save();
    expect(posts).toEqual([]);
  });

  it("saves one request for each changed setting, in page order", async () => {
    const posts = serving([WIDGETS, GADGETS]);
    const page = openPage([WIDGETS, GADGETS]);
    page.flip(GADGETS_ID, "Auto-merge");
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    page.flip(WIDGETS_ID, "Auto-merge");
    page.flip(undefined, "Auto-merge");
    expect(await page.save()).toBeNull();
    const path = "/api/projects/settings";
    expect(posts).toEqual([
      { path: "/api/auto-merge", body: { enabled: false } },
      { path, body: { repository: "acme/widgets", auto_merge: false } },
      { path, body: { repository: "acme/widgets", clear_blockers: false } },
      { path, body: { repository: "acme/gadgets", auto_merge: true } },
    ]);
    expect(page.view().changed).toBe(false);
    expect(page.switches()).toMatchObject({
      "widgets Auto-merge": { on: false },
      "widgets Clear blockers automatically": { on: false },
      "gadgets Auto-merge": { on: true },
      "gadgets Clear blockers automatically": { on: true },
    });
  });

  it("keeps only a failed change unsaved and names its project and setting", async () => {
    const isGadgets = ({ body }: Post) => JSON.stringify(body).includes("acme/gadgets");
    const posts = serving([WIDGETS, GADGETS], isGadgets);
    const page = openPage([WIDGETS, GADGETS]);
    page.flip(GADGETS_ID, "Clear blockers automatically");
    page.flip(WIDGETS_ID, "Auto-merge");
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(await page.save()).toBe(
      "Clear blockers automatically for gadgets could not be saved. " +
        "Auto-merge for widgets and Clear blockers automatically for widgets was saved.",
    );
    expect(posts).toHaveLength(3);
    expect(page.view().status).toBe("Change not saved yet.");
    expect(page.view().saved.projects).toMatchObject([
      { auto_merge: false, clear_blockers: false },
      { auto_merge: false, clear_blockers: true },
    ]);
    expect(page.switches()["gadgets Clear blockers automatically"]?.on).toBe(false);

    await page.save();
    expect(posts.slice(3)).toEqual([
      {
        path: "/api/projects/settings",
        body: { repository: "acme/gadgets", clear_blockers: false },
      },
    ]);
  });

  it("does not adopt an answer of another shape", async () => {
    globalThis.fetch = mock(() =>
      Promise.resolve(Response.json({ repository: "acme/widgets", auto_merge: "off" })),
    ) as unknown as typeof fetch;
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Auto-merge");
    expect(await page.save()).toBe("Auto-merge for widgets could not be saved.");
    expect(page.view().saved.projects?.[0]?.auto_merge).toBe(true);
  });

  // The answer to a Clear blockers save whose auto-merge choices could not be read.
  const choicesUnread = ({ body }: Post) =>
    JSON.stringify(body).includes("clear_blockers") ? { auto_merge: null } : {};

  it("keeps the auto-merge it read when a save answers null for it", async () => {
    serving([WIDGETS], undefined, choicesUnread);
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(await page.save()).toBeNull();
    expect(page.switches()).toMatchObject({
      "widgets Auto-merge": { on: true },
      "widgets Clear blockers automatically": { on: false },
    });
  });

  it("keeps the auto-merge it saved when a later save answers null for it", async () => {
    serving([WIDGETS], undefined, choicesUnread);
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Auto-merge");
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(await page.save()).toBeNull();
    expect(page.switches()["widgets Auto-merge"]?.on).toBe(false);
  });

  it("still drops a staged auto-merge flipped back after a save answers null for it", async () => {
    const isAutoMerge = ({ body }: Post) => JSON.stringify(body).includes("auto_merge");
    serving([WIDGETS], isAutoMerge, choicesUnread);
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Auto-merge");
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(await page.save()).toContain("Auto-merge for widgets could not be saved.");
    page.flip(WIDGETS_ID, "Auto-merge");
    expect(page.switches()["widgets Auto-merge"]?.on).toBe(true);
    expect(page.view().changed).toBe(false);
  });

  it("applies an answer that spells the repository in another letter case", async () => {
    serving([WIDGETS], undefined, () => ({ repository: "Acme/Widgets" }));
    const page = openPage([WIDGETS]);
    page.flip(WIDGETS_ID, "Clear blockers automatically");
    expect(await page.save()).toBeNull();
    expect(page.view().changed).toBe(false);
    expect(page.switches()["widgets Clear blockers automatically"]?.on).toBe(false);
  });

  it("saves a project's settings before the settings drawn under them", async () => {
    const posts = serving([WIDGETS]);
    const page = openPage([WIDGETS]);
    page.choosePoll(10);
    page.flip(WIDGETS_ID, "Auto-merge");
    expect(await page.save()).toBeNull();
    expect(posts.map(({ path }) => path)).toEqual(["/api/projects/settings", "/api/poll-interval"]);
  });

  it("disables every project switch while the page saves", () => {
    const section = openPage([WIDGETS, GADGETS])
      .htmlWhileSaving()
      .match(/<section aria-labelledby="config-projects".*?<\/section>/)?.[0];
    expect(section?.match(/<button[^>]*role="switch"[^>]*disabled=""/g)).toHaveLength(4);
  });

  it("re-reads the auto-merge state after a project's auto-merge, not its other switch", () => {
    const switches = { repository: "acme/widgets", auto_merge: true, clear_blockers: true };
    expect(changesMergeState({ setting: "auto_merge:acme/widgets", switches })).toBe(true);
    expect(changesMergeState({ setting: "clear_blockers:acme/widgets", switches })).toBe(false);
    expect(changesMergeState({ setting: "autoMerge", enabled: true })).toBe(true);
  });

  it.each([
    ["loading", 'role="status"', "Reading the projects…"],
    ["error", 'role="alert"', UNREAD],
  ] as const)(
    "while %s, says so and leaves the page's other settings working",
    (state, role, words) => {
      const page = openPage(state);
      expect(page.section()).toMatch(new RegExp(`<p ${role}[^>]*>${words}</p>`));
      expect(page.section()).toContain(`aria-busy="${state === "loading"}"`);
      expect(page.section()).not.toContain("No projects yet.");
      expect(Object.keys(page.switches())).toEqual(["Auto-merge"]);
      page.flip(undefined, "Auto-merge");
      expect(page.view().changed).toBe(true);
      expect(page.html()).toMatch(/aria-checked="true"[^>]*data-minutes="15"/);
    },
  );
});
