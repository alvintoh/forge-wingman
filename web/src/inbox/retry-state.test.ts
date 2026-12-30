import { afterAll, afterEach, beforeEach, describe, expect, it, jest, mock, spyOn } from "bun:test";
import { hookHost } from "../hook-host";
import type { InboxRun } from "./run";

const host = hookHost();
mock.module("react", () => host.module);
const { useRetries } = await import("./retry-state");
const TWO_MINUTES_MS = 120_000;

const RETRY_KEY = "forge-wingman.inbox.retries";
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
  let reject: (error: unknown) => void = () => {};
  const promise = new Promise<Response>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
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
    note: "Keep the old flag name.",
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

describe("useRetries across page changes", () => {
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

  function setup() {
    const refresh = mock(() => {});
    const announce = mock(() => {});
    let runs: readonly InboxRun[] | undefined;
    const current = () => host.render(() => useRetries(refresh, announce, runs));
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

  it("keeps a retry in flight across a page change and finishes it with the same note", async () => {
    const calls = answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(JSON.stringify({ status: "queued", attempt: 1 }), { status: 200 }),
    );
    const view = setup();
    let hook = view.current();

    void hook.sendRetry(run(), "Keep the old flag name.");
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({ status: "sending" });
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");
    expect(storage.length).toBe(1);

    host.reset();
    hook = view.use([run()]);
    expect(hook.retries["run-1"]).toEqual({ status: "sending" });
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("");
    expect(view.refresh).toHaveBeenCalledTimes(1);
    expect(view.announce).toHaveBeenCalledWith(
      "Retry queued for FRG-591 in alvintoh/forge-wingman.",
    );
    expect(calls).toHaveLength(2);
    expect(calls[1]?.url).toBe("/api/runs/run-1/retry");
    expect(calls[1]?.init?.body).toBe('{"note":"Keep the old flag name.","expected_attempt":0}');
    expect(storage.length).toBe(0);
  });

  it("shows a resumed refusal only once the list still holds the run", async () => {
    const calls = answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(JSON.stringify({ reason: "already-queued" }), { status: 409 }),
    );
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({ status: "sending" });
    expect(view.refresh).toHaveBeenCalled();

    hook = view.use([run()]);
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({
      status: "failed",
      words: "This run is already queued.",
    });
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");

    host.reset();
    hook = view.use([run()]);
    expect(hook.retries["run-1"]).toEqual({
      status: "failed",
      words: "This run is already queued.",
    });
    expect(calls).toHaveLength(2);

    view.use([]);
    hook = view.use([]);
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("");
    expect(storage.length).toBe(0);
  });

  it("drops a resumed retry whose run the inbox no longer lists without resending", async () => {
    answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");

    host.reset();
    hook = view.use([]);
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("");
    expect(storage.length).toBe(0);
  });

  it("drops a resumed retry answered 409 when the list says the run moved on", async () => {
    const calls = answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(JSON.stringify({ reason: "pr-closed" }), { status: 409 }),
    );
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({ status: "sending" });
    expect(calls).toHaveLength(2);

    hook = view.use([]);
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("");
    expect(storage.length).toBe(0);
  });

  it("reports a retry whose request never left and clears failure keeping its note", async () => {
    const pending = deferred();
    answering(() => pending.promise);
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");
    pending.reject(new TypeError("Failed to fetch"));
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({
      status: "failed",
      words: "The retry could not be sent. Your note is kept.",
    });
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");

    hook.clearRetryFailure(run());
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");
    expect(storage.length).toBe(0);
  });

  it("holds a resumed retry whose request rejects until the list is read", async () => {
    answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : Promise.reject(new TypeError("Failed to fetch")),
    );
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({ status: "sending" });
    expect(view.refresh).toHaveBeenCalled();

    hook = view.use([run()]);
    hook = view.current();
    expect(hook.retries["run-1"]).toEqual({
      status: "failed",
      words: "The retry could not be sent. Your note is kept.",
    });
    expect(hook.draftOf("run-1")).toBe("Keep the old flag name.");
  });

  it("aborts the in-flight retry on expiry without logging a failure", async () => {
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    const hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");
    const signal = calls[0]?.init?.signal;
    expect(signal?.aborted).toBe(false);

    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    await flush();
    expect(signal?.aborted).toBe(false);
    jest.advanceTimersByTime(1);
    await flush();
    expect(signal?.aborted).toBe(true);
    const after = view.current();
    expect(after.retries["run-1"]).toBeUndefined();
    expect(errors).not.toHaveBeenCalled();
  });

  it("ignores a late success after expiry", async () => {
    const pending = deferred();
    answering(() => pending.promise, false);
    const view = setup();
    const hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");
    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    expect(view.current().retries["run-1"]).toEqual({ status: "sending" });
    jest.advanceTimersByTime(1);
    pending.resolve(
      new Response(JSON.stringify({ status: "queued", attempt: 1 }), { status: 200 }),
    );
    await flush();
    const after = view.current();
    expect(after.retries["run-1"]).toBeUndefined();
    expect(view.announce).not.toHaveBeenCalled();
    expect(view.refresh).not.toHaveBeenCalled();
    expect(storage.length).toBe(0);
  });

  it("keeps an in-flight retry when a read omits the run until it answers", async () => {
    const pending = deferred();
    answering(() => pending.promise);
    const view = setup();
    const hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");
    let after = view.use([]);
    expect(after.retries["run-1"]).toEqual({ status: "sending" });
    pending.resolve(
      new Response(JSON.stringify({ status: "queued", attempt: 1 }), { status: 200 }),
    );
    await flush();
    after = view.current();
    expect(after.retries["run-1"]).toBeUndefined();
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("ignores a late rejection after expiry and malformed stored retries", async () => {
    const pending = deferred();
    answering(() => pending.promise, false);
    const view = setup();
    let hook = view.current();
    void hook.sendRetry(run(), "Keep the old flag name.");
    jest.advanceTimersByTime(TWO_MINUTES_MS);
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);
    pending.reject(new TypeError("Failed to fetch"));
    await flush();
    hook = view.current();
    expect(hook.retries["run-1"]).toBeUndefined();

    storage.setItem(
      RETRY_KEY,
      JSON.stringify({
        bad: null,
        badState: entry(null),
        noNote: { ...entry({ status: "sending" }), note: undefined },
        wrong: { ...entry({ status: "failed", words: "x" }), ticket: 3 },
        old: entry({ status: "failed", words: "x" }, { expiresAt: Date.now() - 1 }),
      }),
    );
    host.reset();
    const fresh = setup();
    hook = fresh.current();
    expect(hook.retries).toEqual({});
    expect(hook.draftOf("bad")).toBe("");
  });

  it("does not replay a stored retry for a run on another attempt", () => {
    storage.setItem(
      RETRY_KEY,
      JSON.stringify({
        "run-1": entry({ status: "sending" }),
      }),
    );
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.use([run({ attempt: 1 })]);
    hook = view.current();
    expect(calls).toHaveLength(0);
    expect(hook.retries["run-1"]).toBeUndefined();
    expect(hook.draftOf("run-1")).toBe("");
    expect(storage.length).toBe(0);
  });
});
