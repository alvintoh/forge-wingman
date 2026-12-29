import { afterAll, afterEach, beforeEach, describe, expect, it, mock, spyOn } from "bun:test";
import * as router from "@tanstack/react-router";
import type { ReactElement, ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { elementsOf, press } from "../element-tree";
import { hookHost } from "../hook-host";
import type { ProjectSwitches } from "./project-switches";

const host = hookHost();
const realRouter = { ...router };
let blocker: { shouldBlockFn: () => boolean; enableBeforeUnload: boolean } | undefined;
mock.module("react", () => host.module);
mock.module("@tanstack/react-router", () => ({
  ...realRouter,
  useBlocker: (options: typeof blocker) => {
    blocker = options;
  },
}));
const { ProjectWindow } = await import("./project-window");
// After the mocks, so these are the very components the window draws.
const { ActionButton, ButtonPair } = await import("../action-button");
const { SwitchRow } = await import("./switch");
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("@tanstack/react-router", () => realRouter);
});

const WIDGETS: ProjectSwitches = {
  repository: "acme/widgets",
  name: "widgets",
  auto_merge: true,
  front_end: true,
  clear_blockers: true,
};
const NO_EFFECT = "No effect now: Auto-merge on Configuration is off.";
const ANSWER = {
  repository: "acme/widgets",
  auto_merge: false,
  front_end: true,
  clear_blockers: true,
};

type Reply = (response: Response) => void;

// openWindow opens the settings window of project over a dialog element that says what was asked of it.
function openWindow(project: ProjectSwitches = WIDGETS, mainOff = false) {
  host.reset();
  const log: string[] = [];
  let saved = project;
  const dialog = {
    open: false,
    showModal: () => {
      dialog.open = true;
      log.push("showModal");
    },
    close: () => {
      dialog.open = false;
      log.push("close");
    },
    querySelector: (selector: string) => ({ focus: () => log.push(`focus ${selector}`) }),
    getBoundingClientRect: () => ({ left: 100, right: 200, top: 100, bottom: 200 }),
  };

  const draw = (): ReactElement<Record<string, unknown>> =>
    host.render(
      () =>
        ProjectWindow({
          project: saved,
          mainOff,
          onClose: () => log.push("closed"),
          onAnswered: (repository, switches) =>
            log.push(`answered ${repository} ${switches.auto_merge}`),
          onEnded: (changes) => log.push(`ended ${Object.keys(changes).join()}`),
        }),
      (tree) => Reflect.set(Object(tree.props.ref), "current", dialog),
    );

  const parts = () => elementsOf(draw(), [SwitchRow, ButtonPair]);
  const button = (label: string) => {
    const pair = parts().find(({ type }) => type === ButtonPair);
    const buttons = [pair?.props.back, pair?.props.action] as ReactNode[];
    const found = elementsOf(buttons, [ActionButton]).find(({ props }) => props.label === label);
    if (found === undefined) {
      throw new Error(`no ${label} button`);
    }
    return found;
  };
  const row = (name: string) => {
    const found = parts().find(({ type, props }) => type === SwitchRow && props.name === name);
    if (found === undefined) {
      throw new Error(`no ${name} switch`);
    }
    return found;
  };
  draw();
  return {
    log,
    dialog,
    draw,
    html: () => renderToStaticMarkup(draw()),
    button,
    row,
    flip: (name: string) => press(row(name), "onToggle"),
    save: () => press(button("SAVE"), "onClick"),
    reread: (next: ProjectSwitches) => {
      saved = next;
    },
  };
}

describe("a project's settings window", () => {
  const realFetch = globalThis.fetch;
  let errors: ReturnType<typeof spyOn>;
  let bodies: unknown[] = [];
  let reply: Reply = () => {};

  beforeEach(() => {
    errors = spyOn(console, "error").mockImplementation(() => {});
    bodies = [];
    globalThis.fetch = mock((_url: string, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)));
      return new Promise<Response>((resolve) => {
        reply = resolve;
      });
    }) as unknown as typeof fetch;
  });
  afterEach(() => {
    globalThis.fetch = realFetch;
    errors.mockRestore();
  });

  async function replied(response: Response) {
    reply(response);
    await Bun.sleep(0);
  }

  it("opens as a modal on its first switch, named by the project, with what each switch does", () => {
    const window = openWindow();
    expect(window.log).toEqual(["showModal", "focus button:not(:disabled)"]);
    const html = window.html();
    expect(html).toMatch(/<dialog[^>]*aria-label="widgets settings"/);
    expect(html).toMatch(/<h2[^>]*>widgets<\/h2><p[^>]*>acme\/widgets<\/p>/);
    const sentences = [...html.matchAll(/<p[^>]*>([^<]*)<\/p>/g)].map((m) => m[1]);
    expect(sentences).toEqual([
      "acme/widgets",
      "This project&#x27;s own PRs merge themselves, while Auto-merge on Configuration is on.",
      "On, they merge themselves like any other PR. Off, they wait for you to merge them.",
      "Also starts what a started ticket depends on, in any phase or none, and marks merged tickets Done once nothing is left to check by hand. Off, both are yours to do.",
      "An open blocker is never skipped, and the run and budget limits still apply.",
      "No changes to save.",
    ]);
    expect(html.match(/<h3[^>]*>[^<]*/g)?.map((h) => h.replace(/<[^>]*>/, ""))).toEqual([
      "Auto-merge",
      "Front-end changes",
      "Auto-clear blockers and mark merged tickets Done",
    ]);
  });

  it("says the project's Auto-merge has no effect only while it is on and the page's is off", () => {
    const window = openWindow(WIDGETS, true);
    expect(window.html()).toContain(`>${NO_EFFECT}<`);
    window.flip("Auto-merge");
    expect(window.html()).not.toContain(NO_EFFECT);
    expect(openWindow(WIDGETS, false).html()).not.toContain(NO_EFFECT);
  });

  it("closes without saving from BACK and from a press outside it, not from one inside", () => {
    const window = openWindow();
    window.flip("Auto-merge");
    press(window.button("BACK"), "onClick");
    expect(window.log.slice(2)).toEqual(["close"]);
    const at = (clientX: number) => ({
      target: window.dialog,
      currentTarget: window.dialog,
      clientX,
      clientY: 150,
    });
    press(window.draw(), "onClick", at(150));
    expect(window.log.slice(3)).toEqual([]);
    press(window.draw(), "onClick", at(50));
    expect(window.log.slice(3)).toEqual(["close"]);
    press(window.draw(), "onClose");
    expect(window.log.at(-1)).toBe("closed");
    expect(bodies).toEqual([]);
  });

  it("offers SAVE only while a switch differs from its saved value", () => {
    const window = openWindow();
    expect(window.button("SAVE").props["aria-disabled"]).toBe(true);
    window.save();
    expect(bodies).toEqual([]);
    window.flip("Auto-clear blockers and mark merged tickets Done");
    expect(window.button("SAVE").props["aria-disabled"]).toBe(false);
    expect(window.html()).toContain(">Change not saved yet.<");
    window.flip("Auto-clear blockers and mark merged tickets Done");
    expect(window.button("SAVE").props["aria-disabled"]).toBe(true);
  });

  it("saves only the changed setting, holds every control meanwhile, then closes", async () => {
    const window = openWindow();
    window.flip("Auto-merge");
    const action = window.button("SAVE");
    press(action, "onClick");
    // Again before the next draw, then after it.
    press(action, "onClick");
    window.save();
    expect(bodies).toEqual([{ repository: "acme/widgets", auto_merge: false }]);
    expect(window.html()).toContain(">Saving…<");
    expect(window.row("Auto-merge").props.disabled).toBe(true);
    expect(window.row("Front-end changes").props.disabled).toBe(true);
    const clearRow = window.row("Auto-clear blockers and mark merged tickets Done");
    expect(clearRow.props.disabled).toBe(true);
    expect(window.button("BACK").props.disabled).toBe(true);
    expect(window.button("SAVE").props["aria-disabled"]).toBe(true);
    await replied(Response.json(ANSWER));
    expect(window.log.slice(2)).toEqual([
      "answered acme/widgets false",
      "ended auto_merge",
      "close",
    ]);
  });

  it("keeps what was chosen after a failed save, and saves again only what the list says is left", async () => {
    const window = openWindow();
    window.flip("Auto-merge");
    window.flip("Auto-clear blockers and mark merged tickets Done");
    window.save();
    await replied(new Response("no", { status: 500 }));
    expect(window.dialog.open).toBe(true);
    expect(window.html()).toMatch(/<p[^>]* role="alert"[^>]*>Not saved. Try again.<\/p>/);
    expect(window.row("Auto-merge").props).toMatchObject({ on: false, disabled: false });
    // The server saves the clear-blockers setting first, so the refused
    // Auto-merge can leave it saved.
    window.reread({ ...WIDGETS, clear_blockers: false });
    window.save();
    expect(bodies).toEqual([
      { repository: "acme/widgets", auto_merge: false, clear_blockers: false },
      { repository: "acme/widgets", auto_merge: false },
    ]);
  });

  it("has nothing left to save once the list read again shows a failed save was made", async () => {
    const window = openWindow();
    window.flip("Auto-merge");
    window.save();
    await replied(new Response("no", { status: 500 }));
    window.reread({ ...WIDGETS, auto_merge: false });
    expect(window.html()).toMatch(/<p[^>]* role="status"[^>]*>No changes to save.</);
  });

  it("stays open while a save is under way, whatever asks it to close", async () => {
    const window = openWindow();
    const outside = {
      target: window.dialog,
      currentTarget: window.dialog,
      clientX: 50,
      clientY: 150,
    };
    expect(window.draw().props["closedby"]).toBe("closerequest");
    window.flip("Auto-merge");
    window.save();
    expect(window.draw().props["closedby"]).toBe("none");
    press(window.draw(), "onClick", outside);
    expect(window.log.slice(2)).toEqual([]);
    // A browser that knows no closedby closes it all the same.
    window.dialog.open = false;
    press(window.draw(), "onClose");
    expect(window.log.slice(2)).toEqual(["showModal"]);
    await replied(new Response("no", { status: 500 }));
    expect(window.html()).toContain("Not saved. Try again.");
    expect(window.draw().props["closedby"]).toBe("closerequest");
    press(window.draw(), "onClose");
    expect(window.log.at(-1)).toBe("closed");
  });

  it("holds the browser's Back only from the press on SAVE to its reply", async () => {
    const window = openWindow();
    expect(blocker?.enableBeforeUnload).toBe(false);
    window.flip("Auto-merge");
    expect(blocker?.shouldBlockFn()).toBe(false);
    window.save();
    expect(blocker?.shouldBlockFn()).toBe(true);
    await replied(new Response("no", { status: 500 }));
    expect(blocker?.shouldBlockFn()).toBe(false);
    window.save();
    // The window's close goes back itself, so a save that was made holds nothing either.
    await replied(Response.json(ANSWER));
    expect(blocker?.shouldBlockFn()).toBe(false);
  });

  it("holds the page behind it still, and ties SAVE and itself to the words that say more", () => {
    const html = openWindow().html();
    expect(html).toMatch(/<dialog[^>]* data-lock-scroll=/);
    const [, repository = ""] = /<dialog[^>]* aria-describedby="([^"]*)"/.exec(html) ?? [];
    expect(html).toContain(`<p id="${repository}"`);
    const [, status = ""] = /<p id="([^"]*)" role="status"/.exec(html) ?? [];
    expect(html).toMatch(new RegExp(`<button[^>]* aria-describedby="${status}"[^>]*>.*?SAVE`));
  });

  it("draws the failure as a new element, so it is announced", async () => {
    const window = openWindow();
    const line = () =>
      elementsOf(window.draw(), [SwitchRow, ButtonPair]).find(({ props }) =>
        ["status", "alert"].includes(String(props.role)),
      );
    window.flip("Auto-merge");
    const before = line();
    window.save();
    await replied(new Response("no", { status: 500 }));
    expect(line()?.props.role).toBe("alert");
    expect(line()?.key).not.toBe(before?.key);
  });

  it("drops the failure at the next change", async () => {
    const window = openWindow();
    window.flip("Auto-merge");
    window.save();
    await replied(new Response("no", { status: 500 }));
    window.flip("Auto-clear blockers and mark merged tickets Done");
    expect(window.html()).toContain(">Change not saved yet.<");
  });

  it("leaves a window gone before the reply gone, and still hands the answer on", async () => {
    const window = openWindow();
    window.flip("Auto-merge");
    window.save();
    window.dialog.open = false;
    await replied(Response.json(ANSWER));
    expect(window.log.slice(2)).toEqual(["answered acme/widgets false", "ended auto_merge"]);
  });
});
