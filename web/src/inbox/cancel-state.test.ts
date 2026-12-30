import { afterAll, afterEach, beforeEach, describe, expect, it, jest, mock, spyOn } from "bun:test";
import { hookHost } from "../hook-host";
import type { InboxRun } from "./run";

const host = hookHost();
mock.module("react", () => host.module);
const { cancelKey, isCancelHeld, useCancels } = await import("./cancel-state");
const TWO_MINUTES_MS = 120_000;

const CANCEL_KEY = "forge-wingman.inbox.cancels";
const realFetch = globalThis.fetch;
let errors: ReturnType<typeof spyOn>;

function fakeStorage() {
  const values = new Map<string, string>();
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => {
      values.set(key, value);
    },
    removeItem: (key: string) => {
      values.delete(key);
    },
    clear: () => {
      values.clear();
    },
    key: (index: number) => [...values.keys()][index] ?? null,
    get length() {
      return values.size;
    },
  };
}

let storage: ReturnType<typeof fakeStorage>;

function deferred() {
  let resolve: (response: Response) => void = () => {};
  const promise = new Promise<Response>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

type Call = { url: string; init: RequestInit | undefined };

function answering(
  answer: (call: Call, index: number) => Promise<Response> | Response,
  respectSignal = true,
): Call[] {
  const calls: Call[] = [];
  globalThis.fetch = Object.assign(
    async (input: RequestInfo | URL, init?: RequestInit) => {
      const call = { url: String(input), init };
      calls.push(call);
      const result = answer(call, calls.length - 1);
      const signal = init?.signal;
      if (!respectSignal || signal === undefined) {
        return result;
      }
      return new Promise<Response>((resolve, reject) => {
        const abort = () => reject(new Error("aborted"));
        if (signal.aborted) {
          abort();
          return;
        }
        signal.addEventListener("abort", abort, { once: true });
        Promise.resolve(result).then(
          (response) => {
            signal.removeEventListener("abort", abort);
            resolve(response);
          },
          (err: unknown) => {
            signal.removeEventListener("abort", abort);
            reject(err);
          },
        );
      });
    },
    { preconnect: realFetch.preconnect },
  ) as unknown as typeof fetch;
  return calls;
}

function run(over: Partial<InboxRun> = {}): InboxRun {
  return {
    run: "run-1",
    ticket: "FRG-591",
    repo: "alvintoh/forge-wingman",
    pr_url: "https://github.com/alvintoh/forge-wingman/pull/7",
    wait_reason: "",
    updated_at: "2026-12-30T00:00:00Z",
    head_sha: "abc123",
    attempt: 0,
    ...over,
  };
}

function entry(state: unknown, over: Record<string, unknown> = {}) {
  return {
    state,
    expiresAt: Date.now() + TWO_MINUTES_MS,
    run: "run-1",
    attempt: 0,
    ticket: "FRG-591",
    repo: "alvintoh/forge-wingman",
    ...over,
  };
}

async function flush() {
  for (let i = 0; i < 50; i += 1) {
    await Promise.resolve();
  }
}

describe("useCancels across page changes", () => {
  beforeEach(() => {
    host.reset();
    jest.useFakeTimers();
    jest.setSystemTime(new Date("2026-12-30T12:00:00Z"));
    storage = fakeStorage();
    Reflect.set(globalThis, "sessionStorage", storage);
    errors = spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    jest.useRealTimers();
    Reflect.deleteProperty(globalThis, "sessionStorage");
    globalThis.fetch = realFetch;
    errors.mockRestore();
  });

  afterAll(() => {
    mock.module("react", () => host.restored);
  });

  function setup(
    onAlreadyMerged?: (target: {
      run: string;
      ticket: string;
      repo: string;
      attempt?: number;
    }) => void,
  ) {
    const refresh = mock(() => {});
    const announce = mock(() => {});
    let runs: readonly InboxRun[] | undefined;
    const current = () => host.render(() => useCancels(refresh, announce, runs, onAlreadyMerged));
    return {
      refresh,
      announce,
      current,
      use(runsNext: readonly InboxRun[] | undefined) {
        runs = runsNext;
        return current();
      },
    };
  }

  it("keeps a cancel in flight across a page change, then remembers it cancelled until the run leaves", async () => {
    const calls = answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(JSON.stringify({ status: "cancelled" }), { status: 200 }),
    );
    const view = setup();
    const key = cancelKey(run());
    let hook = view.current();

    void hook.cancel(run());
    hook = view.current();
    expect(hook.cancels[key]).toEqual({ status: "sending" });
    expect(storage.length).toBe(1);

    host.reset();
    hook = view.use([run()]);
    expect(hook.cancels[key]).toEqual({ status: "sending" });
    await flush();
    hook = view.current();
    expect(hook.cancels[key]).toEqual({ status: "cancelled" });
    expect(view.refresh).toHaveBeenCalledTimes(1);
    expect(view.announce).toHaveBeenCalledWith("Cancelled FRG-591 in alvintoh/forge-wingman.");
    expect(calls).toHaveLength(2);
    expect(calls[1]?.url).toBe("/api/runs/run-1/cancel");
    expect(calls[1]?.init?.body).toBe("{}");

    host.reset();
    hook = view.use([run()]);
    expect(hook.cancels[key]).toEqual({ status: "cancelled" });
    expect(calls).toHaveLength(2);
    view.use([]);
    hook = view.use([]);
    expect(hook.cancels[key]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("shows an already merged cancel answer as merged rather than a failure", async () => {
    answering(() => new Response(JSON.stringify({ status: "already-merged" }), { status: 200 }));
    const merged = mock(
      (_target: { run: string; ticket: string; repo: string; attempt?: number }) => {},
    );
    const view = setup(merged);
    const key = cancelKey(run());
    const hook = view.current();

    await hook.cancel(run());
    const after = view.current();
    expect(after.cancels[key]).toBeUndefined();
    expect(merged).toHaveBeenCalledWith(
      expect.objectContaining({
        run: "run-1",
        ticket: "FRG-591",
        repo: "alvintoh/forge-wingman",
      }),
    );
    expect(view.announce).toHaveBeenCalledWith(
      "FRG-591 in alvintoh/forge-wingman was already merged.",
    );
    expect(view.refresh).not.toHaveBeenCalled();
    expect(storage.length).toBe(0);
  });

  it("refreshes the list when an already merged cancel has no row marker", async () => {
    answering(() => new Response(JSON.stringify({ status: "already-merged" }), { status: 200 }));
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();

    await hook.cancel(run());
    const after = view.current();
    expect(after.cancels[key]).toBeUndefined();
    expect(view.refresh).toHaveBeenCalledTimes(1);
    expect(storage.length).toBe(0);
  });

  it("ignores a second cancel while the first is in flight", async () => {
    const pending = deferred();
    const calls = answering(() => pending.promise);
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();

    void hook.cancel(run());
    void hook.cancel(run());
    expect(calls).toHaveLength(1);
    pending.resolve(new Response(JSON.stringify({ status: "cancelled" }), { status: 200 }));
    await flush();
    const after = view.current();
    expect(after.cancels[key]).toEqual({ status: "cancelled" });
  });

  it("keeps a failed cancel across a page change and does not hold the row", async () => {
    answering((_call, index) =>
      index === 0 ? new Promise<Response>(() => {}) : new Response("failed", { status: 500 }),
    );
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();
    void hook.cancel(run());

    host.reset();
    const resumed = view.use([run()]);
    await flush();
    const after = view.current();
    expect(resumed.cancels[key]).toEqual({ status: "sending" });
    expect(after.cancels[key]).toEqual({
      status: "failed",
      words: "The surface could not record it. Try again.",
    });
    expect(isCancelHeld(after.cancels[key])).toBe(false);
    expect(view.refresh).not.toHaveBeenCalled();
  });

  it("reports a cancel whose request did not reach the surface", async () => {
    answering(() => Promise.reject(new TypeError("Failed to fetch")));
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();
    await hook.cancel(run());
    const after = view.current();
    expect(after.cancels[key]).toEqual({
      status: "failed",
      words: "The request did not reach the surface.",
    });
    expect(view.refresh).not.toHaveBeenCalled();
  });

  it("keeps an in-flight cancel when a read omits the run until it answers", async () => {
    const pending = deferred();
    answering(() => pending.promise);
    const view = setup();
    const key = cancelKey(run());
    let hook = view.current();
    void hook.cancel(run());
    hook = view.use([]);
    expect(hook.cancels[key]).toEqual({ status: "sending" });
    pending.resolve(new Response(JSON.stringify({ status: "cancelled" }), { status: 200 }));
    await flush();
    hook = view.current();
    expect(hook.cancels[key]).toEqual({ status: "cancelled" });
  });

  it("aborts the in-flight cancel on expiry without logging a failure", async () => {
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();
    void hook.cancel(run());
    const signal = calls[0]?.init?.signal;
    expect(signal?.aborted).toBe(false);

    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    await flush();
    expect(signal?.aborted).toBe(false);
    jest.advanceTimersByTime(1);
    await flush();
    expect(signal?.aborted).toBe(true);
    const after = view.current();
    expect(after.cancels[key]).toBeUndefined();
    expect(errors).not.toHaveBeenCalled();
  });

  it("forgets a cancel on expiry and ignores its late answer", async () => {
    const pending = deferred();
    answering(() => pending.promise, false);
    const view = setup();
    const key = cancelKey(run());
    const hook = view.current();
    void hook.cancel(run());

    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    let after = view.current();
    expect(after.cancels[key]).toEqual({ status: "sending" });
    jest.advanceTimersByTime(1);
    after = view.current();
    expect(after.cancels[key]).toBeUndefined();
    expect(storage.length).toBe(0);

    pending.resolve(new Response(JSON.stringify({ status: "cancelled" }), { status: 200 }));
    await flush();
    after = view.current();
    expect(after.cancels[key]).toBeUndefined();
    expect(view.announce).not.toHaveBeenCalled();
  });

  it("ignores a stored cancel on another attempt and malformed stored entries", () => {
    storage.setItem(
      CANCEL_KEY,
      JSON.stringify({
        "run-1#0": entry({ status: "sending" }),
        bad: null,
        badState: entry(null),
        wrong: { ...entry({ status: "cancelled" }), attempt: "0" },
        old: entry({ status: "failed", words: "old" }, { expiresAt: Date.now() - 1 }),
      }),
    );
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.use([run({ attempt: 1 })]);
    hook = view.current();
    expect(calls).toHaveLength(0);
    expect(hook.cancels).toEqual({});
    expect(storage.length).toBe(0);
  });
});
