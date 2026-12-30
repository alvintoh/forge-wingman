import { afterAll, afterEach, describe, expect, it, mock } from "bun:test";
import type { ReactNode } from "react";
import * as reactDom from "react-dom";
import { elementsOf } from "../element-tree";
import { hookHost } from "../hook-host";
import * as projectFilter from "../project-filter";
import type { RunningRead } from "./read";
import type { RemovalStanding, RunningRun } from "./run";

const host = hookHost();
const realFilter = { ...projectFilter };
const realDom = { ...reactDom };
const realDocument = Reflect.get(globalThis, "document");
const realCSS = Reflect.get(globalThis, "CSS");
mock.module("react", () => host.module);
mock.module("react-dom", () => ({ ...realDom, createPortal: (node: unknown) => node }));
mock.module("../project-filter", () => ({
  ...realFilter,
  useProjectFilter: () => ({ project: null }),
}));
const { RunningList, RunningSection } = await import("./section");
const { RemoveConfirm } = await import("../confirm-dialog");
const { ButtonPair } = await import("../action-button");
const { CancelDialog } = await import("../inbox/cancel-dialog");
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("react-dom", () => realDom);
  mock.module("../project-filter", () => realFilter);
});
afterEach(() => {
  Reflect.set(globalThis, "document", realDocument);
  Reflect.set(globalThis, "CSS", realCSS);
});

type Drawn = ReturnType<typeof elementsOf>;

const RUN: RunningRun = {
  run: "run-1",
  attempt: 2,
  ticket: "ACM-44",
  repo: "acme/tide-clock",
  stage: "building",
  claimed_at: "2026-12-30T00:30:00Z",
  title: "",
  limit_minutes: 120,
};

// hold puts element in ref, as React does before it runs the effects.
function hold(ref: unknown, element: unknown) {
  (ref as { current: unknown }).current = element;
}

// section draws the running section over what the list and a removal say, giving placed the elements
// before the effects run.
function section(
  runs: RunningRun[],
  standing: RemovalStanding | undefined,
  sent: RunningRun[],
  placed?: (drawn: Drawn) => void,
): Drawn {
  const read: RunningRead = {
    state: { status: "ready", runs, removed: [], readAt: 1, askedAt: 1, stale: false },
    fetching: false,
    refresh: () => {},
    retry: () => {},
    standingOf: () => standing,
    remove: async (one) => void sent.push(one as RunningRun),
  };
  const parts = (node: ReactNode) => elementsOf(node, [RunningList, RemoveConfirm]);
  return parts(
    host.render(
      () =>
        RunningSection({
          read,
          minutes: { status: "loading" },
          projects: { status: "ready", total: 0, projects: [], readAt: 1, stale: false },
          refresh: { readAt: 1, stale: false, fetching: false, now: 1, ask: () => {} },
          className: "",
        }),
      (node) => placed?.(parts(node)),
    ),
  );
}

// asked presses run's bin and answers the confirm it opens, and the runs then sent for removal.
function asked(run: RunningRun) {
  host.reset();
  const sent: RunningRun[] = [];
  const find = (type: unknown) => section([run], undefined, sent).find((el) => el.type === type);
  expect(find(RemoveConfirm)).toBeUndefined();
  find(RunningList)?.props.removal.ask(run);
  return { confirm: find(RemoveConfirm)?.props, sent };
}

describe("removing a running build", () => {
  it("asks first, and sends only what REMOVE confirms", () => {
    const { confirm, sent } = asked(RUN);
    expect(confirm.title).toBe("Remove this build?");
    expect(confirm.who).toBe("tide-clock · ACM-44");
    expect(confirm.words).toBe(
      "The build stops and its unsaved work is lost. Its ticket goes on hold.",
    );
    expect(sent).toEqual([]);
    confirm.onConfirm();
    expect(sent).toEqual([RUN]);
  });

  it("says a build has already ended only when the run recorded it", () => {
    expect(asked({ ...RUN, ended: true }).confirm.words).toBe(
      "This build has already ended. Its ticket goes on hold.",
    );
    expect(asked({ ...RUN, ended: "unknown" }).confirm.words).toContain("The build stops");
  });
});

describe("taking a run off the inbox", () => {
  const words = (prUrl: string) =>
    CancelDialog({
      opened: { run: { ...RUN, pr_url: prUrl, updated_at: "", attempt: 0 } },
      onClose: () => {},
      onConfirm: () => {},
    }).props;

  it("says what stays, by whether the run has a pull request", () => {
    expect(words("https://github.com/acme/widgets/pull/1").title).toBe("Remove this run?");
    expect(words("https://github.com/acme/widgets/pull/1").words).toBe(
      "It leaves this list. Its pull request stays open on GitHub, unchanged.",
    );
    expect(words("").words).toBe("It leaves this list. Nothing else changes.");
  });
});

describe("the focus of a removal", () => {
  it("starts on BACK, the button that changes nothing", () => {
    host.reset();
    const log: string[] = [];
    Reflect.set(globalThis, "document", { body: {} });
    const props = {
      opening: {},
      title: "",
      who: "",
      words: "",
      onClose: () => {},
      onConfirm: () => {},
    };
    host.render(
      () => RemoveConfirm(props),
      (node) => {
        const drawn = elementsOf(node, [ButtonPair]);
        const dialog = drawn.find((el) => el.type === "dialog");
        const back = drawn.find((el) => el.type === ButtonPair)?.props.back;
        hold(dialog?.props.ref, { open: false, showModal: () => log.push("open") });
        hold(back.props.ref, { focus: () => log.push(`focus ${back.props.label}`) });
      },
    );
    expect(log).toEqual(["open", "focus BACK"]);
  });

  // page is a document whose focus is on nothing, with a removal's control in the list or not.
  function page() {
    const log: string[] = [];
    const body = {};
    const doc = { body, activeElement: body as unknown };
    let listed = true;
    const spot = { matches: () => true, focus: () => log.push("row") };
    Reflect.set(globalThis, "document", doc);
    Reflect.set(globalThis, "CSS", { escape: (value: string) => value });
    const placed = (drawn: Drawn) => {
      hold(drawn.find((el) => el.type === "section")?.props.ref, {
        querySelector: (selector: string) =>
          listed && selector === '[data-removal="run-1#2"]' ? spot : null,
      });
      hold(drawn.find((el) => el.type === "h2")?.props.ref, { focus: () => log.push("heading") });
    };
    return { log, doc, placed, leave: () => (listed = false) };
  }

  // removing confirms RUN's removal, and draws the section again as the row says so.
  function removing(placed: (drawn: Drawn) => void) {
    asked(RUN).confirm.onConfirm();
    section([RUN], "removing", [], placed);
  }

  it("goes to what the row says, then to the heading once the row is gone, and no further", () => {
    const { log, placed, leave } = page();
    removing(placed);
    expect(log).toEqual(["row"]);
    leave();
    section([], undefined, [], placed);
    expect(log).toEqual(["row", "heading"]);
    section([], undefined, [], placed);
    expect(log).toEqual(["row", "heading"]);
  });

  it("stays where the owner has since put it", () => {
    const { log, doc, placed, leave } = page();
    doc.activeElement = { matches: () => false };
    removing(placed);
    doc.activeElement = doc.body;
    leave();
    section([], undefined, [], placed);
    expect(log).toEqual([]);
  });
});
