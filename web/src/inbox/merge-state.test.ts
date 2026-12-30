import { afterAll, afterEach, beforeEach, describe, expect, it, jest, mock, spyOn } from "bun:test";
import type { ReactElement } from "react";
import { hookHost } from "../hook-host";
import type { InboxRun } from "./run";

const host = hookHost();
mock.module("react", () => host.module);
const { retainInboxRuns, useMerges } = await import("./merge-state");
const TWO_MINUTES_MS = 120_000;
const { InboxProvider } = await import("./read");
type InboxView = {
  state: { status: string; runs: InboxRun[] };
  rows: Record<string, { status: string } | undefined>;
  announcement: string;
  merge: (run: InboxRun, sha: string) => Promise<void>;
  refresh: () => void;
};

const MERGE_KEY = "forge-wingman.inbox.merges";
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
    ticket: "FRG-591",
    repo: "alvintoh/forge-wingman",
    attempt: 0,
    ...over,
  };
}

async function flush() {
  for (let i = 0; i < 50; i += 1) {
    await Promise.resolve();
  }
}

describe("useMerges across page changes", () => {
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
    let runs: readonly InboxRun[] | undefined;
    const current = () => host.render(() => useMerges(refresh, runs));
    return {
      refresh,
      current,
      use(runsNext: readonly InboxRun[] | undefined) {
        runs = runsNext;
        return current();
      },
    };
  }

  it("keeps a merge in flight across a page change, then shows Merged and leaves", async () => {
    const first = deferred();
    const second = deferred();
    const calls = answering((_call, index) => (index === 0 ? first.promise : second.promise));
    const view = setup();
    let hook = view.current();

    void hook.merge(run(), "abc123");
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merging", sha: "abc123" });
    expect(storage.length).toBe(1);

    host.reset();
    hook = view.use([run()]);
    expect(hook.rows["run-1"]).toEqual({ status: "merging", sha: "abc123" });

    second.resolve(new Response(JSON.stringify({ status: "already-merged" }), { status: 200 }));
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    expect(hook.announcement).toContain("Merged FRG-591 in alvintoh/forge-wingman.");
    expect(calls).toHaveLength(2);
    expect(calls[1]?.url).toBe("/api/runs/run-1/merge");
    expect(calls[1]?.init?.body).toBe('{"expected_head_sha":"abc123"}');

    jest.advanceTimersByTime(3_000);
    expect(view.refresh).toHaveBeenCalledTimes(1);

    view.use([]);
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("does not POST a remembered merge whose run the inbox no longer lists", () => {
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");
    expect(calls).toHaveLength(1);

    host.reset();
    hook = view.use([]);
    hook = view.current();
    expect(calls).toHaveLength(1);
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("shows a refusal after a page change, and keeps a retryable refusal", async () => {
    answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(JSON.stringify({ reason: "draft" }), { status: 409 }),
    );
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({
      status: "failed",
      words: "The pull request is still a draft.",
      sha: "abc123",
      retry: false,
    });
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("verifies a resumed merge GitHub refused, so a concurrent winner shows Merged", async () => {
    const calls = answering((_call, index) => {
      if (index === 0) {
        return new Promise<Response>(() => {});
      }
      if (index === 1) {
        return new Response(
          JSON.stringify({ reason: "github-refused", detail: "Pull Request is not mergeable" }),
          { status: 409 },
        );
      }
      return new Response(JSON.stringify({ status: "already-merged" }), { status: 200 });
    });
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    expect(calls).toHaveLength(3);
    expect(calls[2]?.url).toBe("/api/runs/run-1/merge");
  });

  it("still shows a genuine resumed GitHub refusal after verifying it", async () => {
    answering((_call, index) =>
      index === 0
        ? new Promise<Response>(() => {})
        : new Response(
            JSON.stringify({ reason: "github-refused", detail: "Pull Request is not mergeable" }),
            { status: 409 },
          ),
    );
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({
      status: "failed",
      words: "GitHub refused the merge: Pull Request is not mergeable",
      sha: "abc123",
      retry: true,
    });
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("settles a failed merge when the resumed verification alone rejects", async () => {
    answering((_call, index) => {
      if (index === 0) {
        return new Promise<Response>(() => {});
      }
      if (index === 1) {
        return new Response(
          JSON.stringify({ reason: "github-refused", detail: "Pull Request is not mergeable" }),
          { status: 409 },
        );
      }
      return Promise.reject(new TypeError("Failed to fetch"));
    });
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({
      status: "failed",
      words: "GitHub refused the merge: Pull Request is not mergeable",
      sha: "abc123",
      retry: true,
    });
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("holds a lost answer until the list is read, then reports it", async () => {
    answering((_call, index) => {
      if (index === 0) {
        return new Promise<Response>(() => {});
      }
      return Promise.reject(new TypeError("Failed to fetch"));
    });
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");

    host.reset();
    hook = view.use([run()]);
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merging", sha: "abc123" });
    expect(view.refresh).toHaveBeenCalled();

    hook = view.use([run()]);
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({
      status: "failed",
      words: "The merge could not be sent. Try again.",
      sha: "abc123",
      retry: true,
    });
  });

  it("drops a lost answer when the list no longer lists the run", async () => {
    answering((_call, index) => {
      if (index === 0) {
        return new Promise<Response>(() => {});
      }
      return Promise.reject(new TypeError("Failed to fetch"));
    });
    const view = setup();
    let hook = view.current();
    void hook.merge(run({ run: "run-2" }), "abc123");

    host.reset();
    hook = view.use([run({ run: "run-2" })]);
    await flush();
    hook = view.use([]);
    hook = view.current();
    expect(hook.rows["run-2"]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("keeps an in-flight merge when the inbox omits it, then lets Merged settle", async () => {
    const pending = deferred();
    answering((_call, index) => (index === 0 ? pending.promise : new Promise<Response>(() => {})));
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");
    hook = view.use([run()]);
    expect(hook.rows["run-1"]?.status).toBe("merging");

    hook = view.use([]);
    expect(hook.rows["run-1"]?.status).toBe("merging");
    expect(storage.length).toBe(1);

    pending.resolve(new Response(JSON.stringify({ status: "merged" }), { status: 200 }));
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    expect(hook.announcement).toContain("Merged FRG-591 in alvintoh/forge-wingman.");

    jest.advanceTimersByTime(3_000);
    hook = view.use([]);
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
  });

  it("forgets a merge after two minutes with no result and ignores its late answer", async () => {
    const pending = deferred();
    answering(() => pending.promise, false);
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");
    hook = view.current();
    expect(hook.rows["run-1"]?.status).toBe("merging");

    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    hook = view.current();
    expect(hook.rows["run-1"]?.status).toBe("merging");
    jest.advanceTimersByTime(1);
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);

    pending.resolve(new Response(JSON.stringify({ status: "merged" }), { status: 200 }));
    await flush();
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("aborts the in-flight merge on expiry without logging a failure", async () => {
    const calls = answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.current();
    void hook.merge(run(), "abc123");
    const signal = calls[0]?.init?.signal;
    expect(signal?.aborted).toBe(false);

    jest.advanceTimersByTime(TWO_MINUTES_MS - 1);
    await flush();
    expect(signal?.aborted).toBe(false);
    jest.advanceTimersByTime(1);
    await flush();
    expect(signal?.aborted).toBe(true);
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(errors).not.toHaveBeenCalled();
  });

  it("drops a stale failed merge when the run moves to a new attempt", () => {
    storage.setItem(
      MERGE_KEY,
      JSON.stringify({
        "run-1": entry({ status: "failed", words: "old", sha: "abc123", retry: true }),
      }),
    );
    answering(() => new Response(null, { status: 500 }));
    const view = setup();
    let hook = view.use([run({ attempt: 1 })]);
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(storage.length).toBe(0);
  });

  it("drops a restored merged row whose hold passed and refreshes once", () => {
    storage.setItem(
      MERGE_KEY,
      JSON.stringify({
        "run-1": entry(
          { status: "merged" },
          { holdUntil: Date.now() - 1, expiresAt: Date.now() + TWO_MINUTES_MS },
        ),
      }),
    );
    answering(() => new Promise<Response>(() => {}));
    const view = setup();
    let hook = view.use([run()]);
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    hook = view.current();
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(view.refresh).toHaveBeenCalledTimes(1);
    expect(storage.length).toBe(0);

    hook = view.use([run()]);
    hook = view.use([run()]);
    expect(hook.rows["run-1"]).toBeUndefined();
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("does not restamp an already merged row when a cancel reports it merged", async () => {
    answering(() => new Response(JSON.stringify({ status: "merged" }), { status: 200 }));
    const view = setup();
    let hook = view.current();
    await hook.merge(run(), "abc123");
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    jest.advanceTimersByTime(1_000);
    hook.markMerged(run());
    hook = view.current();
    expect(hook.rows["run-1"]).toEqual({ status: "merged" });
    jest.advanceTimersByTime(2_000);
    expect(view.refresh).toHaveBeenCalledTimes(1);
  });

  it("retains a merging or merged row that a re-read omitted", () => {
    const run1 = run({ run: "run-1" });
    const run2 = run({ run: "run-2" });
    const previous = new Map([
      ["run-1", run1],
      ["run-2", run2],
    ]);
    const kept = retainInboxRuns(previous, [], {
      "run-1": { status: "merging", sha: "abc123" },
      "run-2": { status: "failed", words: "no", sha: "abc123", retry: true },
    });
    expect(kept.map((row) => row.run)).toEqual(["run-1"]);
    expect(
      retainInboxRuns(previous, [], { "run-1": { status: "merged" } }).map((row) => row.run),
    ).toEqual(["run-1"]);
    const fresh = run({ run: "run-1", title: "Fresh" });
    const run3 = run({ run: "run-3" });
    expect(retainInboxRuns(previous, [fresh, run3], {}).map((row) => row.title ?? row.run)).toEqual(
      ["Fresh", "run-3"],
    );
  });

  it("ignores a malformed remembered merge and an expired one", () => {
    storage.setItem(
      MERGE_KEY,
      JSON.stringify({
        bad: null,
        badState: entry(null),
        wrong: { ...entry({ status: "merging", sha: "abc" }), ticket: 7 },
        old: entry({ status: "merged" }, { expiresAt: Date.now() - 1 }),
      }),
    );
    answering(() => new Promise<Response>(() => {}));
    const view = setup();
    const hook = view.current();
    expect(hook.rows).toEqual({});
  });

  it("keeps the merged row through a re-read that omitted it until the hold ends", async () => {
    let inboxReads = 0;
    const mergePending = deferred();
    answering((call) => {
      if (call.url === "/api/inbox") {
        inboxReads += 1;
        return new Response(JSON.stringify({ runs: inboxReads === 1 ? [run()] : [] }), {
          status: 200,
        });
      }
      return mergePending.promise;
    });
    const provider = () => {
      const element: ReactElement<{ value: InboxView }> = host.render(() =>
        InboxProvider({ children: null }),
      );
      return element.props.value;
    };
    let value = provider();
    await flush();
    value = provider();
    expect(value.state.runs.map((item) => item.run)).toEqual(["run-1"]);

    void value.merge(run(), "abc123");
    value = provider();
    expect(value.rows["run-1"]).toEqual({ status: "merging", sha: "abc123" });

    value.refresh();
    await flush();
    value = provider();
    expect(value.rows["run-1"]).toEqual({ status: "merging", sha: "abc123" });
    expect(value.state.runs.map((item) => item.run)).toEqual(["run-1"]);

    mergePending.resolve(new Response(JSON.stringify({ status: "merged" }), { status: 200 }));
    await flush();
    value = provider();
    expect(value.rows["run-1"]).toEqual({ status: "merged" });
    expect(value.state.runs.map((item) => item.run)).toEqual(["run-1"]);
    expect(value.announcement).toContain("Merged");

    jest.advanceTimersByTime(3_000);
    value = provider();
    await flush();
    value = provider();
    value = provider();
    expect(value.rows["run-1"]).toBeUndefined();
    expect(value.state.runs).toEqual([]);
  });
});
