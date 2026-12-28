import { afterAll, beforeEach, describe, expect, it, mock } from "bun:test";
import * as router from "@tanstack/react-router";
import { hookHost } from "../hook-host";
import type { Project, ProjectsRead } from "../project-list";

const host = hookHost();
const realRouter = { ...router };
type Entry = { page: string; search: { project?: string }; state: object };
type Move = Omit<Entry, "page"> & { replace?: boolean; resetScroll?: boolean };

// The browser's history, as entries with the one on screen at `at`.
let entries: Entry[] = [];
let at = 0;
let scrolledToTop = false;
const arrive = (page: string, project?: string) => {
  entries = [...entries.slice(0, at + 1), { page, search: { project }, state: {} }];
  at = entries.length - 1;
};
const back = () => {
  at -= 1;
};
mock.module("react", () => host.module);
mock.module("@tanstack/react-router", () => ({
  ...realRouter,
  useSearch: () => entries[at]?.search,
  useNavigate:
    () =>
    ({ search, state = {}, replace = false, resetScroll = true }: Move) => {
      scrolledToTop = resetScroll;
      at += replace ? 0 : 1;
      entries = [...entries.slice(0, at), { page: "config", search, state }];
    },
  useRouter: () => ({
    history: {
      back,
      get location() {
        return entries[at];
      },
    },
  }),
}));
const { useProjectWindow } = await import("./use-project-window");
const realDocument = Reflect.get(globalThis, "document");
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("@tanstack/react-router", () => realRouter);
  Reflect.set(globalThis, "document", realDocument);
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
  front_end: true,
  clear_blockers: true,
};
const GADGETS: Project = { ...WIDGETS, repository: "acme/gadgets" };
const ANSWER = {
  repository: "acme/widgets",
  auto_merge: false,
  front_end: true,
  clear_blockers: true,
};

describe("useProjectWindow", () => {
  let projects: Project[] = [];
  let status: ProjectsRead["state"]["status"] = "ready";
  let log: string[] = [];
  let onPage: string[] = [];

  beforeEach(() => {
    host.reset();
    entries = [];
    arrive("overview");
    arrive("config");
    projects = [WIDGETS, GADGETS];
    status = "ready";
    log = [];
    onPage = ["config-projects", "config-projects-acme/widgets"];
    Reflect.set(globalThis, "document", {
      getElementById: (id: string) =>
        onPage.includes(id) ? { focus: () => log.push(`focus ${id}`) } : null,
    });
  });

  function useHosted() {
    return useProjectWindow(
      { state: { status, projects }, refresh: () => log.push("list") },
      {
        reloadConfig: () => log.push("config"),
        reloadAutonomy: () => log.push("autonomy"),
      },
    );
  }
  const use = () => host.render(useHosted);

  // here is the page on screen, the project its address names, and how many entries lie beneath.
  const here = () => ({ page: entries[at]?.page, project: entries[at]?.search.project, at });
  const FOCUSED = ["focus config-projects-acme/widgets"];

  it("opens a pressed row on an entry of its own, which Back leaves for the page and its row", () => {
    expect(use().open).toBeNull();
    use().show("acme/widgets");
    expect(scrolledToTop).toBe(false);
    expect(here()).toEqual({ page: "config", project: "acme/widgets", at: 2 });
    expect(use().open).toMatchObject({ name: "widgets", auto_merge: true });
    expect(log).toEqual([]);
    back();
    expect(use().open).toBeNull();
    expect(here()).toEqual({ page: "config", project: undefined, at: 1 });
    expect(log).toEqual(FOCUSED);
    // Forward opens it again.
    at += 1;
    expect(use().open).toMatchObject({ name: "widgets" });
  });

  it("takes a row's entry off when the window closes itself, so one Back leaves the page", () => {
    use().show("acme/widgets");
    use().shut();
    expect(use().open).toBeNull();
    expect(here()).toEqual({ page: "config", project: undefined, at: 1 });
    expect(log).toEqual(FOCUSED);
    back();
    expect(here().page).toBe("overview");
  });

  it("clears the address in place for a window a link opened, whose entry beneath is not its own", () => {
    entries = [];
    at = 0;
    arrive("autonomy", "acme/widgets");
    arrive("config", "acme/widgets");
    expect(use().open).toMatchObject({ name: "widgets" });
    use().shut();
    expect(use().open).toBeNull();
    expect(here()).toEqual({ page: "config", project: undefined, at: 1 });
    expect(log).toEqual(FOCUSED);
    back();
    expect(here()).toMatchObject({ page: "autonomy", project: "acme/widgets" });
  });

  it("keeps an address until the list is read, then opens it or, unlisted, clears it", () => {
    for (const [project, open] of [
      ["acme/gadgets", "acme/gadgets"],
      ["acme/gone", undefined],
    ] as const) {
      host.reset();
      arrive("config", project);
      status = "loading";
      projects = [];
      expect(use()).toMatchObject({ open: null, rows: null });
      expect(here().project).toBe(project);
      status = "ready";
      projects = [WIDGETS, GADGETS];
      expect(use().open?.repository).toBe(open);
      expect(here().project).toBe(open);
    }
  });

  it("keeps the window of a project a later read drops, then focuses the heading", () => {
    arrive("config", "acme/widgets");
    use();
    projects = [GADGETS];
    onPage = ["config-projects"];
    expect(use().open).toMatchObject({ repository: "acme/widgets", name: "widgets" });
    expect(use().rows?.map(({ repository }) => repository)).toEqual(["acme/gadgets"]);
    use().shut();
    expect(use().open).toBeNull();
    expect(log).toEqual(["focus config-projects"]);
    // Named again, it is one the list does not hold.
    arrive("config", "acme/widgets");
    expect(use().open).toBeNull();
    expect(here().project).toBeUndefined();
  });

  it("shows an answer over the list on screen when it lands, until the next read", () => {
    const sent = use();
    projects = [WIDGETS, GADGETS];
    use();
    sent.answered("acme/widgets", ANSWER);
    expect(use().rows?.[0]?.auto_merge).toBe(false);
    projects = [WIDGETS, GADGETS];
    expect(use().rows?.[0]?.auto_merge).toBe(true);
  });

  it("reads the list and the page's marks again after a save, and the auto-merge state for its own", () => {
    use().ended({ clear_blockers: false });
    expect(log).toEqual(["list", "config"]);
    log = [];
    use().ended({ auto_merge: false });
    expect(log).toEqual(["list", "config", "autonomy"]);
    log = [];
    use().ended({ front_end: false });
    expect(log).toEqual(["list", "config", "autonomy"]);
  });
});
