import { afterAll, beforeEach, describe, expect, it, mock } from "bun:test";
import * as router from "@tanstack/react-router";
import autonomyFixture from "../../fixtures/autonomy.json";
import { elementsOf, press } from "../element-tree";
import { hookHost } from "../hook-host";
import * as projectList from "../project-list";
import type { Project } from "../project-list";
import * as readHook from "../stats/use-read";

const host = hookHost();
const realRouter = { ...router };
const realList = { ...projectList };
const realRead = { ...readHook };

let search: { project?: string } = {};
let log: string[] = [];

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
const STATE = { status: "ready", total: 1, projects: [WIDGETS], readAt: 0, stale: true };

mock.module("react", () => host.module);
mock.module("@tanstack/react-router", () => ({
  ...realRouter,
  useSearch: () => search,
  useNavigate: () => (to: { search: { project?: string } }) => {
    search = to.search;
  },
  useRouter: () => ({ history: { location: { state: {} } } }),
  useCanGoBack: () => false,
}));
mock.module("../project-list", () => ({
  ...realList,
  useProjects: () => ({ state: STATE, refresh: () => log.push("list") }),
}));
mock.module("../stats/use-read", () => ({
  ...realRead,
  useRead: (url: string) => ({
    ...(url === "/api/autonomy"
      ? { status: "ready", body: autonomyFixture }
      : { status: "loading" }),
    url,
    reload: () => log.push(url),
  }),
}));
const { Configuration, SettingsCard } = await import("./config");
// After the mocks, so these are the very components the page draws.
const { ButtonPair } = await import("../action-button");
const { ProjectWindow } = await import("../config/project-window");
const realDocument = Reflect.get(globalThis, "document");
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("@tanstack/react-router", () => realRouter);
  mock.module("../project-list", () => realList);
  mock.module("../stats/use-read", () => realRead);
  Reflect.set(globalThis, "document", realDocument);
});

// drawn is the page's settings card, and the window open over it, if one is.
function drawn() {
  const all = elementsOf(host.render(Configuration), [SettingsCard, ProjectWindow, ButtonPair]);
  return {
    card: all.find(({ type }) => type === SettingsCard),
    window: all.find(({ type }) => type === ProjectWindow),
  };
}

function openWindow() {
  const { window } = drawn();
  if (window === undefined) {
    throw new Error("no window is open");
  }
  return window;
}

describe("a project's settings window on the page", () => {
  beforeEach(() => {
    host.reset();
    search = { project: "acme/widgets" };
    log = [];
    Reflect.set(globalThis, "document", { getElementById: () => null });
  });

  it("leaves the page and its address once closed", () => {
    press(openWindow(), "onClose");
    expect(search).toEqual({});
    expect(drawn().window).toBeUndefined();
  });

  it("hands what a save answered to the project's row and to the window", () => {
    const answered = openWindow().props["onAnswered"];
    if (typeof answered !== "function") {
      throw new Error("the window hands its answer nowhere");
    }
    answered("acme/widgets", {
      repository: "acme/widgets",
      auto_merge: false,
      front_end: true,
      clear_blockers: true,
    });
    expect(openWindow().props.project).toMatchObject({ auto_merge: false });
    expect(drawn().card?.props.projects).toMatchObject({ rows: [{ auto_merge: false }] });
  });

  it("reads the list, the page's marks and the auto-merge state again after a save", () => {
    press(openWindow(), "onEnded", { auto_merge: false });
    expect(log).toEqual(["list", "/api/config", "/api/autonomy"]);
  });

  it("tells the card when the list on screen is an earlier read", () => {
    expect(drawn().card?.props.projects).toMatchObject({ status: "ready", stale: true });
  });
});
