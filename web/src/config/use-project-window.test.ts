import { afterAll, beforeEach, describe, expect, it, mock } from "bun:test";
import * as router from "@tanstack/react-router";
import { hookHost } from "../hook-host";
import type { Project, ProjectsRead } from "../project-list";

const host = hookHost();
const realRouter = { ...router };
let search: { project?: string } = {};
mock.module("react", () => host.module);
mock.module("@tanstack/react-router", () => ({
  ...realRouter,
  useSearch: () => search,
  useNavigate: () => (to: { search: { project?: string } }) => {
    search = to.search;
  },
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
  clear_blockers: true,
};
const GADGETS: Project = { ...WIDGETS, repository: "acme/gadgets" };
const ANSWER = { repository: "acme/widgets", auto_merge: false, clear_blockers: true };

describe("useProjectWindow", () => {
  let projects: Project[] = [];
  let status: ProjectsRead["state"]["status"] = "ready";
  let log: string[] = [];
  let onPage: string[] = [];

  beforeEach(() => {
    host.reset();
    search = {};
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

  it("opens the pressed project by its address, and shutting it clears that and focuses the row", () => {
    expect(use().open).toBeNull();
    use().show("acme/widgets");
    expect(search).toEqual({ project: "acme/widgets" });
    expect(use().open).toMatchObject({ name: "widgets", auto_merge: true });
    use().shut();
    expect(search).toEqual({});
    expect(log).toEqual(["focus config-projects-acme/widgets"]);
    expect(use().open).toBeNull();
  });

  it("keeps an address until the list is read, then opens it or, unlisted, clears it", () => {
    for (const [project, open] of [
      ["acme/gadgets", "acme/gadgets"],
      ["acme/gone", undefined],
    ] as const) {
      host.reset();
      search = { project };
      status = "loading";
      projects = [];
      expect(use()).toMatchObject({ open: null, rows: null });
      expect(search).toEqual({ project });
      status = "ready";
      projects = [WIDGETS, GADGETS];
      expect(use().open?.repository).toBe(open);
      expect(search).toEqual(open === undefined ? {} : { project });
    }
  });

  it("keeps the window of a project a later read drops, then focuses the heading", () => {
    search = { project: "acme/widgets" };
    use();
    projects = [GADGETS];
    onPage = ["config-projects"];
    expect(use().open).toMatchObject({ repository: "acme/widgets", name: "widgets" });
    expect(use().rows?.map(({ repository }) => repository)).toEqual(["acme/gadgets"]);
    use().shut();
    expect(log).toEqual(["focus config-projects"]);
    expect(use().open).toBeNull();
    // Named again, it is one the list does not hold.
    search = { project: "acme/widgets" };
    expect(use().open).toBeNull();
    expect(search).toEqual({});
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
  });
});
