import { describe, expect, it, mock } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { InboxProvider } from "./inbox";
import { AppShell, MenuScreens } from "./menu";
import * as media from "./use-media";

const realUseMedia = media.useMedia;

// wide is whether the page is drawn beside the menu. No server render reports a media query as
// matching, so the column and the Collapse control at its foot are drawn only while this is on.
let wide = false;

mock.module("./use-media", () => ({
  ...media,
  useMedia: (query: string) => (wide ? true : realUseMedia(query)),
}));

const LABELS = ["Overview", "Statistics", "Autonomy", "Plans", "Configuration"];

async function menu(rail: boolean, path = "/"): Promise<string> {
  const root = createRootRoute({
    component: () => <MenuScreens rail={rail} actions={5} project={null} />,
  });
  const home = createRoute({ getParentRoute: () => root, path: "/" });
  const projects = createRoute({ getParentRoute: () => root, path: "/projects" });
  const router = createRouter({
    routeTree: root.addChildren([home, projects]),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  await router.load();
  return renderToString(<RouterProvider router={router} />);
}

// shell is AppShell drawn with the menu as a column, so the screens' icons and the Collapse
// control at its foot are the ones the app draws.
async function shell(): Promise<string> {
  wide = true;
  try {
    const root = createRootRoute({ component: () => <AppShell>{null}</AppShell> });
    const home = createRoute({ getParentRoute: () => root, path: "/" });
    const router = createRouter({
      routeTree: root.addChildren([home]),
      history: createMemoryHistory({ initialEntries: ["/"] }),
    });
    await router.load();
    return renderToString(
      <InboxProvider>
        <RouterProvider router={router} />
      </InboxProvider>,
    );
  } finally {
    wide = false;
  }
}

// The link names in the order the menu lists them, each with its destination.
function links(html: string): { name: string; href: string }[] {
  return [...html.matchAll(/<a aria-label="([^"]*)"[^>]*href="([^"]*)"/g)].map((m) => ({
    name: m[1] ?? "",
    href: m[2] ?? "",
  }));
}

// The first path drawn after an element's label.
function pathAfter(html: string, label: string): string {
  const from = html.indexOf(label);
  if (from < 0) {
    throw new Error(`the menu draws nothing after ${label}`);
  }
  return html.slice(from).match(/<path d="([^"]*)"/)?.[1] ?? "";
}

// The size each icon's shape spans in the 22px box it is drawn in, as the drawing's keyline sets it:
// a screen icon is a path in a 24-unit box, so its shape is that box scaled by 22/24.
const KEYLINE: Record<string, { width: number; height: number }> = {
  Overview: { width: 18.33, height: 14.67 },
  Statistics: { width: 18.33, height: 14.67 },
  Autonomy: { width: 18.33, height: 18.33 },
  Plans: { width: 16.5, height: 16.5 },
  Configuration: { width: 16.53, height: 18.33 },
  Collapse: { width: 11.92, height: 11.92 },
};

const ICON_BOX = 22;
const PATH_BOX = 24;
const CENTRE = ICON_BOX / 2;
const TURN = Math.PI * 2;
const TOLERANCE = 0.25;

// The numbers each path command these icons use takes.
const COMMAND_ARGS: Record<string, number> = { A: 7, H: 1, L: 2, M: 2, V: 1 };

// addArc adds an arc's true extent: its two ends, and the point on each side of the box its sweep
// crosses, so a bulge past an end counts.
function addArc(
  xs: number[],
  ys: number[],
  from: readonly [number, number],
  radii: readonly [number, number],
  flags: readonly [boolean, boolean],
  to: readonly [number, number],
): void {
  const [x0, y0] = from;
  const [rx, ry] = radii;
  const [large, sweep] = flags;
  const [x1, y1] = to;
  if (rx !== ry) {
    throw new Error("the icon path holds an elliptical arc this test cannot measure");
  }
  if (x0 === x1 && y0 === y1) {
    return;
  }
  xs.push(x0, x1);
  ys.push(y0, y1);
  const dx = (x0 - x1) / 2;
  const dy = (y0 - y1) / 2;
  const half = dx * dx + dy * dy;
  const radius = half > rx * rx ? Math.sqrt(half) : rx;
  const factor = Math.sqrt((radius * radius - half) / half);
  const side = large === sweep ? -1 : 1;
  const centreX = side * factor * dy + (x0 + x1) / 2;
  const centreY = side * factor * -dx + (y0 + y1) / 2;
  const start = Math.atan2(y0 - centreY, x0 - centreX);
  const short = Math.atan2(
    (x0 - centreX) * (y1 - centreY) - (y0 - centreY) * (x1 - centreX),
    (x0 - centreX) * (x1 - centreX) + (y0 - centreY) * (y1 - centreY),
  );
  // The flags name one of the arcs the ends and radii allow: the large one is the way round past a
  // half turn, and the sweep flag is its direction.
  const sweepAngle = (sweep ? 1 : -1) * (large ? Math.PI * 2 - Math.abs(short) : Math.abs(short));
  for (let corner = 0; corner < 4; corner += 1) {
    const angle = (corner * Math.PI) / 2;
    // How far round the circle from the arc's start, as a positive turn under a full one.
    const turned = (((angle - start) % TURN) + TURN) % TURN;
    const within = sweepAngle >= 0 ? turned <= sweepAngle : turned - TURN >= sweepAngle;
    if (within) {
      xs.push(centreX + radius * Math.cos(angle));
      ys.push(centreY + radius * Math.sin(angle));
    }
  }
}

// shapeBox is a path's geometric bounding box, its stroke excluded, in the path's own units.
function shapeBox(d: string): { left: number; right: number; top: number; bottom: number } {
  const tokens = d.match(/[A-Za-z]|-?\d*\.?\d+(?:[eE][-+]?\d+)?/g) ?? [];
  const xs: number[] = [];
  const ys: number[] = [];
  let at = 0;
  let command = "";
  let x = 0;
  let y = 0;
  let startX = 0;
  let startY = 0;

  function number(): number {
    const token = tokens[at];
    at += 1;
    const value = Number(token);
    if (Number.isNaN(value)) {
      throw new Error(`the path has no number at ${at}: ${d}`);
    }
    return value;
  }

  while (at < tokens.length) {
    if (/^[A-Za-z]$/.test(tokens[at] ?? "")) {
      command = tokens[at] ?? "";
      at += 1;
      if (command.toUpperCase() === "Z") {
        x = startX;
        y = startY;
        continue;
      }
    }
    const upper = command.toUpperCase();
    const count = COMMAND_ARGS[upper];
    if (count === undefined) {
      throw new Error(`the icon path holds a command this test cannot measure: ${command}`);
    }
    const args: number[] = [];
    for (let taken = 0; taken < count; taken += 1) {
      args.push(number());
    }
    const relative = command !== upper;
    if (upper === "M" || upper === "L") {
      const [nextX, nextY] = args;
      x = relative ? x + nextX : nextX;
      y = relative ? y + nextY : nextY;
      if (upper === "M") {
        startX = x;
        startY = y;
        command = relative ? "l" : "L";
      }
      xs.push(x);
      ys.push(y);
    } else if (upper === "H") {
      const [nextX] = args;
      x = relative ? x + nextX : nextX;
      xs.push(x);
      ys.push(y);
    } else if (upper === "V") {
      const [nextY] = args;
      y = relative ? y + nextY : nextY;
      xs.push(x);
      ys.push(y);
    } else {
      const [rx, ry, rotation, large, sweep, nextX, nextY] = args;
      if (rotation !== 0) {
        throw new Error(`the icon path rotates an arc this test cannot measure: ${d}`);
      }
      const toX = relative ? x + nextX : nextX;
      const toY = relative ? y + nextY : nextY;
      addArc(xs, ys, [x, y], [rx, ry], [large === 1, sweep === 1], [toX, toY]);
      x = toX;
      y = toY;
    }
  }
  return {
    left: Math.min(...xs),
    right: Math.max(...xs),
    top: Math.min(...ys),
    bottom: Math.max(...ys),
  };
}

// shapeOf is a path's size and centre in the 22px box the icon draws it in.
function shapeOf(d: string): { width: number; height: number; centreX: number; centreY: number } {
  const box = shapeBox(d);
  const scale = ICON_BOX / PATH_BOX;
  return {
    width: (box.right - box.left) * scale,
    height: (box.bottom - box.top) * scale,
    centreX: ((box.left + box.right) / 2) * scale,
    centreY: ((box.top + box.bottom) / 2) * scale,
  };
}

describe("the menu", () => {
  it("lists Plans between Autonomy and Configuration in the expanded sidebar and the drawer", async () => {
    const html = await menu(false);
    expect(links(html).map((link) => link.name)).toEqual([
      "Overview, 5 actions",
      "Statistics",
      "Autonomy",
      "Plans",
      "Configuration",
    ]);
    expect(links(html).find((link) => link.name === "Plans")?.href).toBe("/plans");
    for (const label of LABELS) {
      expect(html).toContain(`>${label}</span>`);
    }
  });

  it("lists Plans between Autonomy and Configuration in the icon rail, named by its title", async () => {
    const html = await menu(true);
    expect(links(html).map((link) => link.name)).toEqual([
      "Overview, 5 actions",
      "Statistics",
      "Autonomy",
      "Plans",
      "Configuration",
    ]);
    expect(html).toContain('title="Plans"');
    expect(html).not.toContain(">Plans</span>");
  });

  it("draws Plans' icon as two columns", async () => {
    const html = await menu(false);
    const plans = html.slice(
      html.indexOf('aria-label="Plans"'),
      html.indexOf('aria-label="Configuration"'),
    );
    expect(plans.match(/<path d="M5 3H9[^"]*Z/g)).toHaveLength(1);
    expect(plans).toContain("M15 3H19");
  });

  // A 44px row and the list's 4px gap put each row 48px below the last; anything between two rows adds to it.
  for (const rail of [false, true]) {
    it(`lists every screen as one list of 44px rows, nothing between them (${rail ? "rail" : "expanded"})`, async () => {
      const html = await menu(rail);
      const nav = html.slice(html.indexOf("<nav"), html.indexOf("</nav>"));
      expect(nav.match(/<ul[^>]*>/g)).toEqual(['<ul class="flex flex-col gap-1">']);
      const items = nav.slice(nav.indexOf("<ul"), nav.lastIndexOf("</ul>")).split("<li").slice(1);
      expect(items).toHaveLength(LABELS.length);
      for (const [i, item] of items.entries()) {
        expect(item).toContain(`aria-label="${LABELS[i]}`);
        // A bare <li> holding only its link: a class, a spacer or a rule in or after it is a change here.
        expect(item).toMatch(/^><a /);
        expect(item).toMatch(/<\/a><\/li>$/);
        const link = item.match(/^><a [^>]*class="([^"]*)"/)?.[1].split(" ") ?? [];
        expect(link.filter((name) => /^(min-|max-)?h-/.test(name))).toEqual(["h-11"]);
        expect(link.filter((name) => /^-?m[tby]?-/.test(name))).toEqual([]);
      }
    });
  }

  it("keeps Overview's count beside its label, as a badge on the rail, and marks the current screen", async () => {
    for (const rail of [false, true]) {
      const html = await menu(rail);
      const overview = html.slice(
        html.indexOf('aria-label="Overview'),
        html.indexOf('aria-label="Statistics"'),
      );
      expect(overview).toContain('aria-current="page"');
      expect(overview).toMatch(
        rail
          ? /class="absolute -top-1\.5[^"]*"[^>]*>5<\/span>/
          : /text-micro font-semibold text-ink2">5<\/span>/,
      );
      expect(html.match(/aria-current="page"/g)).toHaveLength(1);
    }
  });

  it("marks Overview current at /projects, the Overview with the Projects modal open", async () => {
    const html = await menu(false, "/projects");
    const overview = html.slice(
      html.indexOf('aria-label="Overview'),
      html.indexOf('aria-label="Statistics"'),
    );
    expect(overview).toContain('aria-current="page"');
    expect(html.match(/aria-current="page"/g)).toHaveLength(1);
  });

  it("draws every icon at its keyline size, centred in the 22px box", async () => {
    const html = await shell();
    const drawn = [
      ...LABELS.map((label) => ({ label, path: pathAfter(html, `aria-label="${label}`) })),
      { label: "Collapse", path: pathAfter(html, 'aria-label="Collapse menu"') },
    ];
    for (const { label, path } of drawn) {
      const size = KEYLINE[label];
      if (size === undefined) {
        throw new Error(`the test keys no shape for ${label}`);
      }
      const shape = shapeOf(path);
      expect({
        icon: label,
        width: Math.abs(shape.width - size.width) <= TOLERANCE,
        height: Math.abs(shape.height - size.height) <= TOLERANCE,
        across: Math.abs(shape.centreX - CENTRE) <= TOLERANCE,
        down: Math.abs(shape.centreY - CENTRE) <= TOLERANCE,
      }).toEqual({ icon: label, width: true, height: true, across: true, down: true });
    }
  });

  it("names the Collapse control and gives it its text in the expanded menu", async () => {
    const html = await shell();
    expect(html).toContain('aria-label="Collapse menu"');
    expect(html).toContain(">Collapse</span>");
  });
});
