import { afterAll, afterEach, beforeEach, describe, expect, it, mock } from "bun:test";
import type { ReactElement } from "react";
import * as realReact from "react";
import { Pager } from "./pager";

type Ref = { current: unknown };
type Effect = {
  deps: unknown[] | undefined;
  run: () => void | (() => void);
  cleanup?: () => void;
};
type PendingEffect = {
  index: number;
  deps: unknown[] | undefined;
  run: () => void | (() => void);
};

let wide = false;
let hookIndex = 0;
let refs: Ref[] = [];
let effects: (Effect | undefined)[] = [];
let pendingEffects: PendingEffect[] = [];

function sameDeps(a: unknown[] | undefined, b: unknown[] | undefined): boolean {
  if (a === undefined || b === undefined || a.length !== b.length) {
    return false;
  }
  return a.every((value, index) => Object.is(value, b[index]));
}

mock.module("react", () => ({
  ...realReact,
  useRef: (initial: unknown) => {
    const index = hookIndex++;
    const existing = refs[index];
    if (existing === undefined) {
      const ref = { current: initial };
      refs[index] = ref;
      return ref;
    }
    return existing;
  },
  useEffect: (run: () => void | (() => void), deps?: unknown[]) => {
    pendingEffects.push({ index: hookIndex++, deps, run });
  },
  useSyncExternalStore: () => {
    hookIndex++;
    return wide;
  },
}));

type PagerTestProps = {
  noun: string;
  total: number;
  page: number;
  pageSize: number;
  onPage: (page: number) => void;
  announce?: boolean;
};

function renderPager(
  overrides: Partial<PagerTestProps> = {},
): ReactElement<Record<string, unknown>> {
  const props: PagerTestProps = {
    noun: "PRs",
    total: 40,
    page: 1,
    pageSize: 10,
    onPage: () => {},
    ...overrides,
  };
  hookIndex = 0;
  pendingEffects = [];
  const tree = Pager(props) as ReactElement<Record<string, unknown>>;
  for (const pending of pendingEffects) {
    const prior = effects[pending.index];
    if (prior !== undefined && sameDeps(prior.deps, pending.deps)) {
      continue;
    }
    prior?.cleanup?.();
    const cleanup = pending.run();
    effects[pending.index] = {
      deps: pending.deps,
      run: pending.run,
      cleanup: typeof cleanup === "function" ? cleanup : undefined,
    };
  }
  return tree;
}

function resetHarness() {
  wide = false;
  hookIndex = 0;
  refs = [];
  effects = [];
  pendingEffects = [];
}

beforeEach(resetHarness);
afterEach(resetHarness);
afterAll(() => {
  mock.module("react", () => realReact);
});

describe("Pager narrowing focus wiring", () => {
  it("moves focus to Previous when the pager narrows while a page number was focused", () => {
    wide = true;
    const tree = renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual(["previous"]);
  });

  it("moves focus to Next when Previous is disabled at the first page", () => {
    wide = true;
    const tree = renderPager({ page: 0 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    wide = false;
    renderPager({ page: 0 });
    expect(focused).toEqual(["next"]);
  });

  it("keeps the focus flag through a blur with no related target on unmount", () => {
    wide = true;
    const tree = renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    const container = { contains: () => false, isConnected: false };
    (tree.props["onNumbersBlur"] as (event: unknown) => void)({
      currentTarget: container,
      relatedTarget: null,
    });
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual(["previous"]);
  });

  it("clears the focus flag when focus moves outside the page numbers", () => {
    wide = true;
    const tree = renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    (tree.props["onNumbersBlur"] as (event: unknown) => void)({
      currentTarget: { contains: () => false, isConnected: true },
      relatedTarget: {},
    });
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual([]);
  });

  it("keeps the focus flag when focus moves between the page numbers", () => {
    wide = true;
    const tree = renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    (tree.props["onNumbersBlur"] as (event: unknown) => void)({
      currentTarget: { contains: () => true, isConnected: true },
      relatedTarget: {},
    });
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual(["previous"]);
  });

  it("clears the focus flag after a blur with no related target while still mounted", async () => {
    wide = true;
    const tree = renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    (tree.props["onNumbersFocus"] as () => void)();
    (tree.props["onNumbersBlur"] as (event: unknown) => void)({
      currentTarget: { contains: () => false, isConnected: true },
      relatedTarget: null,
    });
    await new Promise((done) => setTimeout(done, 10));
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual([]);
  });

  it("leaves focus alone when no page number had focus", () => {
    wide = true;
    renderPager({ page: 1 });
    const focused: string[] = [];
    refs[1]!.current = { focus: () => focused.push("previous") };
    refs[2]!.current = { focus: () => focused.push("next") };
    wide = false;
    renderPager({ page: 1 });
    expect(focused).toEqual([]);
  });
});
