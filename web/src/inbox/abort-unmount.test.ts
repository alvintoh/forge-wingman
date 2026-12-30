import { afterAll, beforeEach, describe, expect, it, mock } from "bun:test";
import * as reactNamespace from "react";
import type { RememberedRequests } from "./merge-state";

const realReact = { ...reactNamespace };
let heldRefs: { current: unknown }[] = [];
let refAt = 0;
let effects: (() => void)[] = [];

const mockReact = {
  ...realReact,
  useRef: (initial: unknown) => {
    const index = refAt++;
    if (!(index in heldRefs)) {
      heldRefs[index] = { current: initial };
    }
    return heldRefs[index];
  },
  useEffect: (run: () => void | (() => void)) => {
    const cleanup = run();
    if (typeof cleanup === "function") {
      effects.push(cleanup);
    }
  },
};

mock.module("react", () => mockReact);
const { useAbortOnUnmount } = await import("./merge-state");

async function flush() {
  for (let i = 0; i < 4; i += 1) {
    await Promise.resolve();
  }
}

function MountAbort(controller: AbortController) {
  const active: { current: RememberedRequests } = {
    current: new Map([["run", { token: 1, controller }]]),
  };
  const sending = { current: new Set(["run"]) };
  refAt = 0;
  useAbortOnUnmount(active, sending);
  const cleanup = effects.pop();
  return { active, sending, cleanup };
}

describe("useAbortOnUnmount", () => {
  beforeEach(() => {
    heldRefs = [];
    effects = [];
  });

  afterAll(() => {
    mock.module("react", () => realReact);
  });

  it("aborts the in-flight requests and clears their tracking on unmount", async () => {
    const controller = new AbortController();
    const mounted = MountAbort(controller);
    expect(controller.signal.aborted).toBe(false);

    mounted.cleanup?.();
    await flush();
    expect(controller.signal.aborted).toBe(true);
    expect(mounted.active.current.size).toBe(0);
    expect(mounted.sending.current.size).toBe(0);
  });

  it("does not abort when StrictMode runs the first cleanup before remounting", async () => {
    const controller = new AbortController();
    const first = MountAbort(controller);
    first.cleanup?.();

    refAt = 0;
    const second = MountAbortWithRefs(controller, first.active, first.sending);
    await flush();
    expect(controller.signal.aborted).toBe(false);

    second.cleanup?.();
    await flush();
    expect(controller.signal.aborted).toBe(true);
  });
});

function MountAbortWithRefs(
  controller: AbortController,
  active: { current: RememberedRequests },
  sending: { current: Set<string> },
) {
  const sets = new Set(["run"]);
  const mapped = new Map([["run", { token: 2, controller }]]);
  active.current = mapped;
  sending.current = sets;
  refAt = 0;
  useAbortOnUnmount(active, sending);
  const cleanup = effects.pop();
  return { active, sending, cleanup };
}
