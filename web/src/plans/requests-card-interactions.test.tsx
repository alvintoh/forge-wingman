import { beforeEach, describe, expect, it } from "bun:test";
import type { ReactElement, ReactNode } from "react";
import * as realReact from "react";
import { readFileSync } from "node:fs";
import { NativeSelect } from "./native-select";
import { RequestsCard } from "./requests-card";
import type { Plan, PlansView, Tokens } from "./view";

// React's renderer normally supplies the hook dispatcher for a component call; this test supplies
// a minimal one by hand so it can rerender RequestsCard without mocking the react module.
type ReactInternals = { H: unknown };
type HookDispatcher = {
  useState: <T>(initial: T | (() => T)) => [T, (next: T | ((previous: T) => T)) => void];
  useSyncExternalStore: () => boolean;
};
const internalsKey = "__CLIENT_INTERNALS_DO_NOT_USE_OR_WARN_USERS_THEY_CANNOT_UPGRADE";
const internals = (realReact as unknown as Record<string, ReactInternals>)[internalsKey];

const isValid = realReact.isValidElement;

type El = ReactElement<Record<string, unknown>>;

let hookIndex = 0;
let hooks: unknown[] = [];
let wide = false;

function setHook(index: number, next: unknown) {
  const previous = hooks[index];
  hooks[index] =
    typeof next === "function" ? (next as (value: unknown) => unknown)(previous) : next;
}

beforeEach(() => {
  hookIndex = 0;
  hooks = [];
  wide = false;
});

const fixture = JSON.parse(
  readFileSync(new URL("../../fixtures/plans.json", import.meta.url), "utf8"),
) as PlansView;
const PLAN = fixture.plans[0] as Plan;
const TOKENS: Tokens = { fresh: 52000, cached: 2200, output: 1500 };
const BUILD: Tokens = { fresh: 900, cached: 60000, output: 800 };

function renderCard(stage = "plan", tokens: Tokens = TOKENS): El {
  hookIndex = 0;
  const previous = internals.H;
  internals.H = {
    useState: <T,>(initial: T | (() => T)) => {
      const index = hookIndex++;
      if (!(index in hooks)) {
        hooks[index] = typeof initial === "function" ? (initial as () => T)() : initial;
      }
      return [hooks[index] as T, (next: T | ((previous: T) => T)) => setHook(index, next)];
    },
    useSyncExternalStore: () => {
      hookIndex++;
      return wide;
    },
  } satisfies HookDispatcher;
  try {
    return RequestsCard({ plan: PLAN, stage, tokens, at: 0 }) as El;
  } finally {
    internals.H = previous;
  }
}

function all(node: ReactNode): El[] {
  if (Array.isArray(node)) {
    return node.flatMap(all);
  }
  if (!isValid(node)) {
    return [];
  }
  const element = node as El;
  if (element.type === NativeSelect) {
    const rendered = NativeSelect(element.props as Parameters<typeof NativeSelect>[0]) as El;
    return all(rendered);
  }
  return [element, ...all(element.props.children as ReactNode)];
}

function text(node: ReactNode): string {
  if (typeof node === "string" || typeof node === "number") {
    return String(node);
  }
  if (Array.isArray(node)) {
    return node.map(text).join("");
  }
  if (!isValid(node)) {
    return "";
  }
  return text((node as El).props.children as ReactNode);
}

function rowName(element: El): string | undefined {
  const row = element.props.row;
  if (typeof row !== "object" || row === null || !("name" in row)) {
    return undefined;
  }
  return typeof row.name === "string" ? row.name : undefined;
}

function blockNames(tree: El): string[] {
  return all(tree)
    .map(rowName)
    .filter((name): name is string => name !== undefined);
}

function selectOf(tree: El): El {
  const select = all(tree).find((element) => element.type === "select");
  if (select === undefined) {
    throw new Error("no select");
  }
  return select;
}

function directionOf(tree: El): El {
  const button = all(tree).find(
    (element) => element.type === "button" && typeof element.props["aria-label"] === "string",
  );
  if (button === undefined) {
    throw new Error("no direction button");
  }
  return button;
}

function pagerOf(tree: El): El {
  const pager = all(tree).find(
    (element) => element.props.noun === "Models" && typeof element.props.page === "number",
  );
  if (pager === undefined) {
    throw new Error("no pager");
  }
  return pager;
}

function headerButton(tree: El, label: string): El {
  const button = all(tree).find(
    (element) => element.type === "button" && text(element.props.children) === label,
  );
  if (button === undefined) {
    throw new Error(`no ${label} header`);
  }
  return button;
}

function sortedHeader(tree: El): { text: string; sort: string } | undefined {
  for (const element of all(tree)) {
    if (element.type !== "th" || element.props.scope !== "col") {
      continue;
    }
    const sort = element.props["aria-sort"];
    if (typeof sort === "string") {
      return { text: text(element.props.children), sort };
    }
  }
  return undefined;
}

function fire(element: El, name: string, event: unknown = {}) {
  const handler = element.props[name];
  if (typeof handler !== "function") {
    throw new Error(`no ${name} handler`);
  }
  (handler as (event: unknown) => void)(event);
}

const isolated = process.env.REQUESTS_CARD_INTERACTIONS_CHILD === "1";

if (!isolated) {
  describe("the requests card's sorting controls", () => {
    it("run in an isolated process", () => {
      const result = Bun.spawnSync({
        cmd: [process.execPath, "test", import.meta.path],
        cwd: process.cwd(),
        env: { ...process.env, REQUESTS_CARD_INTERACTIONS_CHILD: "1" },
      });
      if (result.exitCode !== 0) {
        throw new Error(`${result.stderr.toString()}\n${result.stdout.toString()}`);
      }
    }, 30_000);
  });
} else {
  describe("the requests card's sorting controls", () => {
    it("wires the select and direction button and returns to page one", () => {
      let tree = renderCard();
      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard();
      expect(pagerOf(tree).props.page).toBe(1);

      fire(selectOf(tree), "onChange", { target: { value: "model" } });
      tree = renderCard();
      expect(selectOf(tree).props.value).toBe("model");
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, A to Z");
      expect(pagerOf(tree).props.page).toBe(0);
      expect(blockNames(tree)).toEqual([
        "claude-haiku-5-5",
        "deepseek-v4-flash",
        "deepseek-v4.1-flash",
        "gemini-3.5-flash",
        "glm-5.3",
      ]);

      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard();
      fire(directionOf(tree), "onClick");
      tree = renderCard();
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, Z to A");
      expect(pagerOf(tree).props.page).toBe(0);
      expect(blockNames(tree)).toEqual([
        "qwen3.5-coder",
        "muse-spark-1.3-contributor",
        "minimax-m2.5",
        "llama-4.1-maverick",
        "kimi-k2.5",
      ]);
    });

    it("wires the wide header buttons, reverses the same column and returns to page one", () => {
      wide = true;
      let tree = renderCard();
      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard();
      expect(pagerOf(tree).props.page).toBe(1);

      fire(headerButton(tree, "Cost of this request"), "onClick");
      tree = renderCard();
      expect(sortedHeader(tree)).toEqual({ text: "Cost of this request", sort: "ascending" });
      expect(pagerOf(tree).props.page).toBe(0);

      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard();
      fire(headerButton(tree, "Cost of this request"), "onClick");
      tree = renderCard();
      expect(sortedHeader(tree)).toEqual({ text: "Cost of this request", sort: "descending" });
      expect(pagerOf(tree).props.page).toBe(0);

      fire(headerButton(tree, "Requests a month"), "onClick");
      tree = renderCard();
      expect(sortedHeader(tree)).toEqual({ text: "Requests a month", sort: "descending" });
    });

    it("keeps the sort across the 768px breakpoint", () => {
      let tree = renderCard();
      fire(selectOf(tree), "onChange", { target: { value: "model" } });
      tree = renderCard();
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, A to Z");

      wide = true;
      tree = renderCard();
      expect(sortedHeader(tree)).toEqual({ text: "Model", sort: "ascending" });

      wide = false;
      tree = renderCard();
      expect(selectOf(tree).props.value).toBe("model");
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, A to Z");
    });

    it("keeps the sort but resets the page when the request shape changes", () => {
      let tree = renderCard();
      fire(selectOf(tree), "onChange", { target: { value: "model" } });
      tree = renderCard();
      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard();
      expect(pagerOf(tree).props.page).toBe(1);

      tree = renderCard("build", BUILD);
      expect(pagerOf(tree).props.page).toBe(0);
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, A to Z");
      expect(selectOf(tree).props.value).toBe("model");

      fire(pagerOf(tree), "onPage", 1);
      tree = renderCard("build", BUILD);
      expect(pagerOf(tree).props.page).toBe(1);
      tree = renderCard("build", { ...BUILD, fresh: 901 });
      expect(pagerOf(tree).props.page).toBe(0);
      expect(directionOf(tree).props["aria-label"]).toBe("Sort direction, A to Z");
      expect(selectOf(tree).props.value).toBe("model");
    });
  });
}
