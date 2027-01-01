import { afterAll, afterEach, describe, expect, it, mock } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import autonomyFixture from "../../fixtures/autonomy@acme-widgets.json";
import * as projectList from "../project-list";
import type { Project, ProjectsRead } from "../project-list";
import { validateProjectSearch } from "../project-search";
import * as readHook from "../stats/use-read";

type Element = {
  tag: string;
  attrs: string;
  classes: string[];
  children: Element[];
};

const VOID: Record<string, true> = {
  area: true,
  base: true,
  br: true,
  col: true,
  embed: true,
  hr: true,
  img: true,
  input: true,
  link: true,
  meta: true,
  param: true,
  source: true,
  track: true,
  wbr: true,
};

function parse(html: string): Element {
  const root: Element = { tag: "#root", attrs: "", classes: [], children: [] };
  const stack = [root];
  const tags = /<!--[\s\S]*?-->|<\/([a-zA-Z][\w:-]*)[^>]*>|<([a-zA-Z][\w:-]*)([^>]*?)(\/?)>/g;
  for (const match of html.matchAll(tags)) {
    const [, closing, opening, attrs = "", selfClose = ""] = match;
    if (closing !== undefined) {
      const top = stack[stack.length - 1];
      if (top === undefined || top.tag !== closing) {
        throw new Error(`unexpected closing tag </${closing}>`);
      }
      stack.pop();
      continue;
    }
    if (opening === undefined) {
      continue;
    }
    const className = /(?:^|\s)class="([^"]*)"/.exec(attrs)?.[1] ?? "";
    const element: Element = {
      tag: opening,
      attrs,
      classes: className === "" ? [] : className.split(" "),
      children: [],
    };
    stack[stack.length - 1]?.children.push(element);
    if (selfClose !== "/" && VOID[opening.toLowerCase()] !== true) {
      stack.push(element);
    }
  }
  if (stack.length !== 1) {
    throw new Error(`unclosed tag <${stack[stack.length - 1]?.tag ?? ""}>`);
  }
  return root;
}

function descendants(root: Element): Element[] {
  return root.children.flatMap((child) => [child, ...descendants(child)]);
}

function labeled(root: Element, id: string): Element {
  const found = descendants(root).find((element) =>
    element.attrs.includes(`aria-labelledby="${id}"`),
  );
  if (found === undefined) {
    throw new Error(`no element labelled by ${id}`);
  }
  return found;
}

function nearestAncestor(root: Element, target: Element, match: (e: Element) => boolean): Element {
  const path: Element[] = [];
  function walk(node: Element): boolean {
    if (node === target) {
      return true;
    }
    for (const child of node.children) {
      path.push(node);
      if (walk(child)) {
        return true;
      }
      path.pop();
    }
    return false;
  }
  if (!walk(root)) {
    throw new Error("element is not in the tree");
  }
  for (let i = path.length - 1; i >= 0; i -= 1) {
    const candidate = path[i];
    if (candidate !== undefined && match(candidate)) {
      return candidate;
    }
  }
  throw new Error("no matching ancestor");
}

const LISTED_PROJECT: Project = {
  repository: "acme/widgets",
  linear_project: "Widgets",
  added_at: "2026-01-20T10:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
};

const LISTED: ProjectsRead = {
  state: { status: "ready", total: 1, projects: [LISTED_PROJECT], readAt: 0, stale: false },
  fetching: false,
  refresh: () => {},
  retry: () => {},
};

const realUseRead = readHook.useRead;
const realList = { ...projectList };
const realRead = { ...readHook };
let failing = false;
let currentBody: unknown = autonomyFixture;

mock.module("../project-list", () => ({
  ...realList,
  useProjects: () => LISTED,
}));

mock.module("../stats/use-read", () => ({
  ...realRead,
  useRead: <T,>(url: string | null, guard: (body: unknown) => body is T, token: string) => {
    if (url === "/api/autonomy") {
      if (failing) {
        return { status: "error" as const, url, reload: () => {} };
      }
      if (guard(currentBody)) {
        return { status: "ready" as const, body: currentBody, url, reload: () => {} };
      }
    }
    return realUseRead(url, guard, token);
  },
}));

afterEach(() => {
  failing = false;
  currentBody = autonomyFixture;
});
afterAll(() => {
  mock.module("../project-list", () => realList);
  mock.module("../stats/use-read", () => realRead);
});

// bun does not hoist mock.module, so the page is imported once the mocks are in place.
const { Autonomy } = await import("./autonomy");

async function autonomyPage(): Promise<string> {
  const root = createRootRoute();
  const autonomy = createRoute({
    getParentRoute: () => root,
    path: "/autonomy",
    validateSearch: validateProjectSearch,
    component: Autonomy,
  });
  const router = createRouter({
    routeTree: root.addChildren([autonomy]),
    history: createMemoryHistory({ initialEntries: ["/autonomy"] }),
  });
  await router.load();
  return renderToString(<RouterProvider router={router} />);
}

describe("the Autonomy page's filter and grid", () => {
  it("keeps the filter in a grid holding only the auto-merge card, not the rewrite figures or data", async () => {
    const root = parse(await autonomyPage());
    const filter = descendants(root).find((element) =>
      element.classes.includes("@[51.25rem]:sticky"),
    );
    expect(filter).toBeDefined();
    if (filter === undefined) {
      return;
    }
    const grid = nearestAncestor(root, filter, (element) => element.classes.includes("grid"));
    const inside = descendants(grid);

    expect(
      inside.some((element) => element.attrs.includes('aria-labelledby="auto-merge-card"')),
    ).toBe(true);
    expect(
      inside.some((element) => element.attrs.includes('aria-labelledby="rewrite-title"')),
    ).toBe(false);
    expect(inside.some((element) => element.attrs.includes('aria-labelledby="data-title"'))).toBe(
      false,
    );
    expect(inside.some((element) => element.attrs.includes('id="rewrite-title"'))).toBe(false);
    expect(inside.some((element) => element.attrs.includes('id="data-title"'))).toBe(false);
    expect(grid.classes).toContain("@[51.25rem]:grid-cols-[minmax(0,1fr)_23rem]");
    expect(grid.classes).toContain("@[51.25rem]:gap-x-8");
  });

  it("starts the filter beside the auto-merge card at today's column and width", async () => {
    const html = await autonomyPage();
    const root = parse(html);
    const filter = descendants(root).find((element) =>
      element.classes.includes("@[51.25rem]:sticky"),
    );
    expect(filter?.classes).toEqual(
      expect.arrayContaining([
        "hidden",
        "min-w-0",
        "@[51.25rem]:col-start-2",
        "@[51.25rem]:row-start-1",
        "@[51.25rem]:block",
        "@[51.25rem]:self-start",
      ]),
    );
    const card = labeled(root, "auto-merge-card");
    const cardCell = nearestAncestor(root, card, (element) => element.classes.includes("min-w-0"));
    expect(cardCell.classes).toEqual(
      expect.arrayContaining(["min-w-0", "@[51.25rem]:col-start-1", "@[51.25rem]:row-start-1"]),
    );
  });

  it("keeps the rewrite figures and data after that grid with their drawn gaps", async () => {
    const root = parse(await autonomyPage());
    const rewrite = labeled(root, "rewrite-title");
    const data = labeled(root, "data-title");
    const filter = descendants(root).find((element) =>
      element.classes.includes("@[51.25rem]:sticky"),
    );
    expect(filter).toBeDefined();
    if (filter === undefined) {
      return;
    }
    const grid = nearestAncestor(root, filter, (element) => element.classes.includes("grid"));
    const page = nearestAncestor(root, grid, (element) => element.classes.includes("max-w-desk"));
    expect(page.children.indexOf(grid)).toBeGreaterThan(-1);

    const rewriteBlock = nearestAncestor(root, rewrite, (element) =>
      element.classes.includes("@[51.25rem]:mt-3.5"),
    );
    expect(rewriteBlock.classes).toEqual(
      expect.arrayContaining(["mt-2.5", "min-w-0", "flow-root", "@[51.25rem]:mt-3.5"]),
    );
    expect(page.children).toContain(rewriteBlock);
    expect(page.children.indexOf(rewriteBlock)).toBeGreaterThan(page.children.indexOf(grid));

    expect(data.classes).toEqual(expect.arrayContaining(["mt-10", "min-w-0", "@[51.25rem]:mt-8"]));
    expect(page.children).toContain(data);
    expect(page.children.indexOf(data)).toBeGreaterThan(page.children.indexOf(rewriteBlock));
  });

  it("keeps the phone order: the closed filter disclosure, then the cards", async () => {
    const root = parse(await autonomyPage());
    const page = descendants(root).find((element) => element.classes.includes("max-w-desk"));
    if (page === undefined) {
      throw new Error("no page section");
    }
    const disclosure = descendants(page).find((element) =>
      element.classes.includes("@[51.25rem]:hidden"),
    );
    expect(disclosure).toBeDefined();
    if (disclosure === undefined) {
      return;
    }
    expect(disclosure.classes).toEqual(expect.arrayContaining(["mt-6", "@[51.25rem]:hidden"]));
    const toggle = descendants(disclosure).find((element) => element.tag === "button");
    expect(toggle?.attrs).toContain('aria-expanded="false"');
    const card = labeled(root, "auto-merge-card");
    const cardCell = nearestAncestor(root, card, (element) => element.classes.includes("min-w-0"));
    const grid = nearestAncestor(root, cardCell, (element) => element.classes.includes("grid"));
    expect(grid.classes).toEqual(expect.arrayContaining(["mt-4", "@[51.25rem]:mt-6"]));
    expect(page.children.indexOf(disclosure)).toBeLessThan(page.children.indexOf(grid));
  });

  it("leaves out the filter and the rewrite and data blocks when the read fails", async () => {
    failing = true;
    const html = await autonomyPage();
    const root = parse(html);
    expect(html).toContain("The auto-merge state could not be read.");
    expect(descendants(root).some((element) => element.attrs.includes('id="rewrite-title"'))).toBe(
      false,
    );
    expect(descendants(root).some((element) => element.attrs.includes('id="data-title"'))).toBe(
      false,
    );
    expect(
      descendants(root).some((element) => element.classes.includes("@[51.25rem]:sticky")),
    ).toBe(false);
    expect(
      descendants(root).some((element) => element.classes.includes("@[51.25rem]:mt-3.5")),
    ).toBe(false);
    expect(descendants(root).some((element) => element.attrs.includes("radiogroup"))).toBe(false);
    expect(html).not.toContain('aria-expanded="false"');
    expect(html).not.toContain("The rewrite figures could not be read.");
  });

  it("leaves out the Data section while the rewrite figures cannot be read", async () => {
    currentBody = { ...autonomyFixture, rewrite: null };
    const html = await autonomyPage();
    const root = parse(html);
    expect(html).toContain("The rewrite figures could not be read.");
    expect(descendants(root).some((element) => element.attrs.includes('id="data-title"'))).toBe(
      false,
    );
    expect(
      descendants(root).some((element) => element.classes.includes("@[51.25rem]:sticky")),
    ).toBe(true);
  });
});
