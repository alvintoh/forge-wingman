import * as react from "react";

type Hook = "useState" | "useRef" | "useEffect" | "useId" | "useCallback";

// A copy: mocking the module rewrites the namespace itself.
const realReact = { ...react };

/**
 * hookHost holds the hooks of one component or hook called as a function, so a test can press what it
 * hands out and call it again to see what changed. `module` is React for mock.module, its hooks held
 * only during `render`; `restored` is React as it was.
 *
 * It is not React: an effect's cleanup is ignored and an effect needs a dependency list, useCallback
 * never memoises, a state updater runs at once, and a function given to useState is stored, not
 * called. Nor is an element a test puts in a ref a real one: a stand-in dialog's close() fires no
 * close event, so the test calls onClose itself.
 */
export function hookHost() {
  let held: unknown[] = [];
  let at = 0;
  let effects: (() => void)[] = [];
  let hosting = false;
  let moved = false;

  const changed = (was: unknown, deps: unknown[]) =>
    !Array.isArray(was) || deps.some((dep, i) => !Object.is(dep, was[i]));

  const hosted = {
    useState: (initial: unknown) => {
      const index = at++;
      if (!(index in held)) {
        held[index] = initial;
      }
      const set = (next: unknown) => {
        const value = typeof next === "function" ? next(held[index]) : next;
        moved = moved || !Object.is(value, held[index]);
        held[index] = value;
      };
      return [held[index], set];
    },
    useRef: (initial: unknown) => {
      const index = at++;
      held[index] ??= { current: initial };
      return held[index];
    },
    useEffect: (run: () => void, deps: unknown[]) => {
      const index = at++;
      if (changed(held[index], deps)) {
        held[index] = deps;
        effects.push(run);
      }
    },
    useId: () => `id${at++}`,
    // Held as given: a test reads what the newest call hands out.
    useCallback: (callback: unknown) => callback,
  };

  const pick =
    (name: Hook) =>
    (...args: unknown[]): unknown =>
      Reflect.apply(hosting ? hosted[name] : realReact[name], undefined, args);

  return {
    module: {
      ...realReact,
      useState: pick("useState"),
      useRef: pick("useRef"),
      useEffect: pick("useEffect"),
      useId: pick("useId"),
      useCallback: pick("useCallback"),
    },
    restored: realReact,
    reset: () => {
      held = [];
    },
    // render calls draw until it sets no state while drawing, then hands its result to placed, which
    // sets the refs, and runs the effects.
    render<T>(draw: () => T, placed: (result: T) => void = () => {}): T {
      hosting = true;
      try {
        let result: T;
        do {
          at = 0;
          moved = false;
          result = draw();
        } while (moved);
        placed(result);
        const due = effects;
        effects = [];
        due.forEach((run) => run());
        return result;
      } finally {
        hosting = false;
      }
    },
  };
}
