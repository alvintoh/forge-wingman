import { afterAll, afterEach, beforeEach, describe, expect, it, jest, mock } from "bun:test";
import { hookHost } from "../hook-host";
import type { Inbox } from "./read";
import type { InboxRun } from "./run";

const host = hookHost();
mock.module("react", () => host.module);
const { InboxProvider } = await import("./read");

const NOW = Date.parse("2026-12-30T01:00:00Z");
const STORAGE_KEY = "forge-wingman.inbox.actions";
const realFetch = globalThis.fetch;
const realWindow = Reflect.get(globalThis, "window");
const realError = console.error;

function listed(over: Partial<InboxRun> = {}): InboxRun {
  return {
    run: "run-1",
    ticket: "DEMO-1",
    repo: "acme/widgets",
    pr_url: "https://github.com/acme/widgets/pull/1",
    wait_reason: "front-end",
    updated_at: "2026-12-30T00:30:00Z",
    head_sha: "abc123",
    attempt: 0,
    ...over,
  };
}
const NEWER = listed({ run: "run-0", ticket: "DEMO-0", updated_at: "2026-12-30T00:40:00Z" });
const OLDER = listed({ run: "run-2", ticket: "DEMO-2", updated_at: "2026-12-30T00:20:00Z" });

type Answer = { after: number; status: number; body?: unknown } | { after: number; lost: true };

// What the surface holds: the runs it lists, whether each was merged (not, for one listed, unless
// said), and how it answers the next action.
let runs: InboxRun[] = [];
let merged: Record<string, boolean> = {};
let readable = true;
// How many of the next asks whether a run was merged fail.
let unasked = 0;
let answer: Answer = { after: 0, status: 200 };
let posts: { path: string; body: unknown; keepalive: boolean | undefined; signal: unknown }[] = [];
let reads: string[] = [];
let stored = new Map<string, string>();
let inbox: Inbox;

const later = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

async function surface(path: string, init: RequestInit = {}): Promise<Response> {
  if (init.method === "POST") {
    const sent: unknown = JSON.parse(String(init.body));
    posts.push({ path, body: sent, keepalive: init.keepalive, signal: init.signal });
    const given = answer;
    if (given.after > 0) {
      await later(given.after);
    }
    if ("lost" in given) {
      throw new TypeError("Failed to fetch");
    }
    return json(given.body ?? {}, given.status);
  }
  reads.push(path);
  const run = new URL(path, "http://surface").searchParams.get("merged");
  if (!readable) {
    return new Response("", { status: 500 });
  }
  if (run === null) {
    return json({ runs });
  }
  const known =
    unasked-- > 0
      ? undefined
      : (merged[run] ?? (runs.some((r) => r.run === run) ? false : undefined));
  return known === undefined ? new Response("", { status: 502 }) : json({ merged: known });
}

function draw(): Inbox {
  inbox = host.render(() => InboxProvider({ children: null }).props.value);
  return inbox;
}

// pass lets ms go by, drawing the provider again as each second's answers land.
async function pass(ms: number): Promise<Inbox> {
  for (let gone = 0; gone <= ms; gone += 500) {
    if (gone > 0) {
      jest.advanceTimersByTime(500);
    }
    for (let turn = 0; turn < 30; turn++) {
      await Promise.resolve();
      draw();
    }
  }
  return inbox;
}

// load is a page load: nothing of the last page is left but the tab's storage.
async function load(): Promise<Inbox> {
  jest.clearAllTimers();
  host.reset();
  draw();
  return pass(0);
}

const row = (run = "run-1") => Object.entries(inbox.rows).find(([key]) => key.startsWith(run))?.[1];
const cancelOf = () => Object.values(inbox.cancels)[0];
const retryOf = () => Object.values(inbox.retries)[0];
const shown = () => inbox.state.runs.map((run) => run.ticket);
const remembered = () => JSON.parse(stored.get(STORAGE_KEY) ?? "[]");

beforeEach(async () => {
  jest.useFakeTimers();
  jest.setSystemTime(NOW);
  runs = [NEWER, listed(), OLDER];
  merged = {};
  readable = true;
  unasked = 0;
  answer = { after: 4_000, status: 200, body: { status: "merged" } };
  posts = [];
  reads = [];
  stored = new Map();
  Reflect.set(globalThis, "fetch", surface);
  Reflect.set(globalThis, "window", {
    sessionStorage: {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
    },
  });
  console.error = () => {};
  await load();
});

afterEach(() => {
  jest.useRealTimers();
  Reflect.set(globalThis, "fetch", realFetch);
  Reflect.set(globalThis, "window", realWindow);
  console.error = realError;
});
afterAll(() => {
  mock.module("react", () => host.restored);
});

describe("a merge whose page is left", () => {
  it("still shows Merging when the list is read again meanwhile", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_500);
    inbox.refresh();
    await pass(500);
    expect(row()).toMatchObject({ status: "merging", sha: "abc123" });
    expect(shown()).toEqual(["DEMO-0", "DEMO-1", "DEMO-2"]);
    await pass(3_000);
    expect(row()?.status).toBe("merged");
    expect(posts).toHaveLength(1);
  });

  it("still shows Merging after a reload, and never sends the merge again", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_500);
    await load();
    expect(row()).toMatchObject({ status: "merging", sha: "abc123" });
    await pass(20_000);
    expect(row()?.status).toBe("merging");
    expect(posts).toHaveLength(1);
  });

  it("still shows Merging after a reload whose first read fails", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(500);
    readable = false;
    await load();
    expect(inbox.state.status).toBe("error");
    expect(row()?.status).toBe("merging");
  });

  it("is remembered beside the other actions under way", async () => {
    void inbox.cancel(listed());
    void inbox.merge(listed(), "abc123");
    void inbox.merge(OLDER, "abc123");
    await pass(500);
    await load();
    expect(row("run-1")?.status).toBe("merging");
    expect(row("run-2")?.status).toBe("merging");
    expect(cancelOf()).toEqual({ status: "sending" });
    expect(posts).toHaveLength(3);
  });

  it("is sent so that it outlives the page, and is given up on when no answer comes", async () => {
    void inbox.merge(listed(), "abc123");
    expect(posts[0]).toMatchObject({
      path: "/api/runs/run-1/merge",
      body: { expected_head_sha: "abc123" },
      keepalive: true,
    });
    expect(posts[0]?.signal).toBeInstanceOf(AbortSignal);
  });

  it("is sent once however often it is pressed", async () => {
    void inbox.merge(listed(), "abc123");
    void inbox.merge(listed(), "abc123");
    await pass(500);
    await load();
    void inbox.merge(listed(), "abc123");
    await pass(500);
    expect(posts).toHaveLength(1);
  });
});

describe("a merge that was made", () => {
  it("keeps its row in place and says Merged when the list dropped it before the answer", async () => {
    void inbox.merge(listed(), "abc123");
    runs = [NEWER, OLDER];
    inbox.refresh();
    await pass(1_000);
    expect(shown()).toEqual(["DEMO-0", "DEMO-1", "DEMO-2"]);
    expect(row()?.status).toBe("merging");
    await pass(3_500);
    expect(row()?.status).toBe("merged");
    expect(shown()).toEqual(["DEMO-0", "DEMO-1", "DEMO-2"]);
    await pass(3_000);
    expect(shown()).toEqual(["DEMO-0", "DEMO-2"]);
    expect(remembered()).toEqual([]);
  });

  it("says Merged and leaves by itself after a reload", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_500);
    await load();
    runs = [NEWER, OLDER];
    merged = { "run-1": true };
    await pass(3_000);
    expect(row()?.status).toBe("merged");
    expect(shown()).toEqual(["DEMO-0", "DEMO-1", "DEMO-2"]);
    expect(inbox.announcement).toBe("Merged DEMO-1 in acme/widgets.");
    await pass(3_500);
    expect(row()).toBeUndefined();
    expect(shown()).toEqual(["DEMO-0", "DEMO-2"]);
    expect(posts).toHaveLength(1);
  });

  it("stays Merged, not MERGE PR, until a read drops the run", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(10_000);
    expect(row()?.status).toBe("merged");
    runs = [NEWER, OLDER];
    await pass(3_000);
    expect(row()).toBeUndefined();
  });

  it("is shown as merged when the answer is that it already was", async () => {
    answer = { after: 0, status: 200, body: { status: "already-merged" } };
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()?.status).toBe("merged");
  });

  it("is shown as merged when GitHub refused it for being merged already", async () => {
    answer = { after: 0, status: 409, body: { reason: "github-refused" } };
    runs = [NEWER, OLDER];
    merged = { "run-1": true };
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()?.status).toBe("merged");
  });

  it.each(["github-refused", "no-pull-request"])(
    "is shown as merged after a %s refusal though a read begun before it still lists the run",
    async (reason) => {
      answer = { after: 0, status: 409, body: { reason } };
      merged = { "run-1": true };
      void inbox.merge(listed(), "abc123");
      await pass(0);
      expect(row()?.status).toBe("merged");
    },
  );

  it("still says Merged when the first ask whether it was fails", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_000);
    await load();
    runs = [NEWER, OLDER];
    merged = { "run-1": true };
    unasked = 1;
    await pass(3_000);
    expect(row()?.status).toBe("merging");
    await pass(3_000);
    expect(row()?.status).toBe("merged");
  });
});

describe("a merge that was not made", () => {
  it("says it failed only once the list was read after the refusal", async () => {
    answer = { after: 500, status: 409, body: { reason: "github-refused", detail: "Conflict." } };
    readable = false;
    void inbox.merge(listed(), "abc123");
    await pass(2_000);
    expect(row()?.status).toBe("merging");
    readable = true;
    await pass(3_000);
    expect(row()).toEqual({
      status: "failed",
      words: "GitHub refused the merge: Conflict.",
      sha: "abc123",
      retry: true,
    });
    expect(remembered()).toEqual([]);
  });

  it("says at once why the server refused it, whatever GitHub answers, and reads the list again", async () => {
    answer = { after: 0, status: 409, body: { reason: "not-open" } };
    readable = false;
    const before = reads.length;
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()).toMatchObject({
      status: "failed",
      words: "The pull request is no longer open.",
      retry: false,
    });
    expect(inbox.announcement).toBe(
      "DEMO-1 in acme/widgets was not merged. The pull request is no longer open.",
    );
    expect(reads.slice(before)).toEqual(["/api/inbox"]);
  });

  it("says so to a screen reader when its run left the list unmerged", async () => {
    answer = { after: 0, status: 409, body: { reason: "github-refused" } };
    runs = [NEWER, OLDER];
    merged = { "run-1": false };
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()).toBeUndefined();
    expect(inbox.announcement).toBe("DEMO-1 in acme/widgets was not merged.");
  });

  it("claims no failure of a refused merge nothing can say was not made", async () => {
    answer = { after: 0, status: 409, body: { reason: "github-refused" } };
    runs = [NEWER, OLDER];
    void inbox.merge(listed(), "abc123");
    await pass(3_000);
    expect(row()).toBeUndefined();
    expect(inbox.announcement).toBe("Whether DEMO-1 in acme/widgets was merged could not be read.");
  });

  it("says so at once when the server failed before it asked GitHub, though the list cannot be read", async () => {
    answer = { after: 0, status: 500 };
    await pass(500);
    readable = false;
    const before = reads.length;
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()).toMatchObject({
      status: "failed",
      words: "The merge was not made. Try again.",
      retry: true,
    });
    expect(reads.slice(before)).toEqual(["/api/inbox"]);
  });

  it("says GitHub could not be asked once a read begun after the answer still lists it", async () => {
    answer = { after: 0, status: 502 };
    void inbox.merge(listed(), "abc123");
    await pass(9_500);
    expect(row()?.status).toBe("merging");
    await pass(3_000);
    expect(row()).toMatchObject({
      status: "failed",
      words: "GitHub could not be asked. Try again.",
      retry: true,
    });
  });

  it("says at once when the surface has no merging set up", async () => {
    answer = { after: 0, status: 503 };
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()).toMatchObject({
      words: "Merging is not set up on this surface.",
      retry: false,
    });
  });

  it("offers no retry of a refusal one cannot change", async () => {
    answer = { after: 0, status: 409, body: { reason: "head-moved" } };
    void inbox.merge(listed(), "abc123");
    await pass(0);
    expect(row()).toMatchObject({ status: "failed", retry: false });
    inbox.clearRefusal(listed());
    await pass(0);
    expect(row()).toBeUndefined();
  });

  it("with no answer, says so only once no server can be making it", async () => {
    answer = { after: 0, lost: true };
    void inbox.merge(listed(), "abc123");
    await pass(40_000);
    expect(row()?.status).toBe("merging");
    await pass(10_000);
    expect(row()).toMatchObject({
      status: "failed",
      words: "The merge was not made. Try again.",
      retry: true,
    });
    inbox.clearRefusal(listed());
    await pass(0);
    expect(row()?.status).toBe("failed");
    expect(posts).toHaveLength(1);
    void inbox.merge(listed(), "abc123");
    expect(posts).toHaveLength(2);
  });

  it("does not take a row GitHub was not read for as its answer", async () => {
    answer = { after: 0, lost: true };
    void inbox.merge(listed(), "abc123");
    runs = [listed({ head_sha: undefined })];
    await pass(60_000);
    expect(row()?.status).toBe("merging");
  });
});

describe("a remembered merge", () => {
  it("is dropped when its run was closed, not merged", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_000);
    await load();
    runs = [NEWER, OLDER];
    merged = { "run-1": false };
    await pass(3_000);
    expect(row()).toBeUndefined();
    expect(shown()).toEqual(["DEMO-0", "DEMO-2"]);
    expect(remembered()).toEqual([]);
  });

  it("is dropped, saying so, when nothing can say whether it was merged", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_000);
    await load();
    runs = [NEWER, OLDER];
    await pass(6_000);
    expect(row()).toBeUndefined();
    expect(inbox.announcement).toBe("Whether DEMO-1 in acme/widgets was merged could not be read.");
  });

  it("gives its row back after 2 minutes with no result", async () => {
    answer = { after: 0, lost: true };
    void inbox.merge(listed(), "abc123");
    readable = false;
    await pass(119_000);
    expect(row()?.status).toBe("merging");
    await pass(1_500);
    expect(row()).toBeUndefined();
    expect(shown()).toContain("DEMO-1");
    expect(inbox.announcement).toBe("Whether DEMO-1 in acme/widgets was merged could not be read.");
    expect(remembered()).toEqual([]);
    await pass(3_000);
    const before = reads.length;
    await pass(10_000);
    expect(reads).toHaveLength(before);
  });

  it("counts its 2 minutes from the press, not from a reload", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_000);
    readable = false;
    await pass(59_000);
    await load();
    await pass(58_000);
    expect(row()?.status).toBe("merging");
    await pass(3_000);
    expect(row()).toBeUndefined();
  });

  it("never shows on a later attempt of its run", async () => {
    void inbox.merge(listed(), "abc123");
    await pass(1_000);
    await load();
    runs = [listed({ attempt: 1 })];
    merged = { "run-1": false };
    await pass(3_000);
    expect(row()).toBeUndefined();
    expect(shown()).toEqual(["DEMO-1"]);
  });

  it("is not restored when it is expired, dated ahead or unreadable", async () => {
    const entry = { action: "merge", run: listed() };
    for (const text of [
      JSON.stringify([{ ...entry, at: NOW - 120_000 }]),
      JSON.stringify([{ ...entry, at: NOW + 60_000 }]),
      JSON.stringify([{ ...entry, run: { run: "run-1" }, at: NOW }]),
      JSON.stringify([{ ...entry, action: "close", at: NOW }]),
      JSON.stringify({ ...entry, at: NOW }),
      "not JSON",
    ]) {
      stored.set(STORAGE_KEY, text);
      await load();
      expect(inbox.rows).toEqual({});
    }
    stored.set(STORAGE_KEY, JSON.stringify([{ ...entry, at: NOW - 30_000 }]));
    await load();
    expect(row()?.status).toBe("merging");
  });

  it("lasts as long as the page when the browser refuses storage", async () => {
    const refuse = () => {
      throw new Error("storage is off");
    };
    Reflect.set(globalThis, "window", { sessionStorage: { getItem: refuse, setItem: refuse } });
    void inbox.merge(listed(), "abc123");
    await pass(500);
    expect(row()?.status).toBe("merging");
    expect(posts).toHaveLength(1);
  });
});

describe("a cancel", () => {
  it("is still under way after a reload, and leaves with its run", async () => {
    void inbox.cancel(listed());
    await pass(500);
    await load();
    expect(cancelOf()).toEqual({ status: "sending" });
    runs = [NEWER, OLDER];
    await pass(3_000);
    expect(cancelOf()).toBeUndefined();
    expect(posts.map((post) => post.path)).toEqual(["/api/runs/run-1/cancel"]);
  });

  it("says after a reload that it was not recorded, once the server is done with it", async () => {
    void inbox.cancel(listed());
    await pass(500);
    await load();
    await pass(48_000);
    expect(cancelOf()).toEqual({
      status: "failed",
      words: "The surface could not record it. Try again.",
    });
    expect(posts).toHaveLength(1);
  });

  it("reads Cancelled until its run leaves the list", async () => {
    answer = { after: 0, status: 200, body: { status: "cancelled" } };
    void inbox.cancel(listed());
    await pass(1_000);
    expect(cancelOf()).toEqual({ status: "cancelled" });
    runs = [];
    await pass(3_000);
    expect(cancelOf()).toBeUndefined();
  });

  it("says at once that the surface could not record it, though the list cannot be read", async () => {
    answer = { after: 0, status: 500 };
    await pass(500);
    readable = false;
    const before = reads.length;
    void inbox.cancel(listed());
    await pass(0);
    expect(cancelOf()).toEqual({
      status: "failed",
      words: "The surface could not record it. Try again.",
    });
    expect(reads).toHaveLength(before + 1);
  });

  it("sent again after one that was written all the same reads Cancelled", async () => {
    answer = { after: 0, status: 500 };
    void inbox.cancel(listed());
    await pass(0);
    answer = { after: 0, status: 200, body: { status: "already-cancelled" } };
    void inbox.cancel(listed());
    await pass(0);
    expect(cancelOf()).toEqual({ status: "cancelled" });
  });

  it("says at once why it was refused, though the list cannot be read", async () => {
    answer = { after: 0, status: 409, body: { reason: "not-waiting" } };
    readable = false;
    void inbox.cancel(listed());
    await pass(0);
    expect(cancelOf()).toEqual({
      status: "failed",
      words: "The run is no longer waiting on you.",
    });
  });

  it("gives its row back without a word when nothing tells what became of it", async () => {
    answer = { after: 0, lost: true };
    readable = false;
    void inbox.cancel(listed());
    await pass(121_000);
    expect(cancelOf()).toBeUndefined();
    expect(inbox.announcement).toBe("");
  });

  it("says at once that cancelling is not set up", async () => {
    answer = { after: 0, status: 503 };
    readable = false;
    void inbox.cancel(listed());
    await pass(0);
    expect(cancelOf()).toEqual({
      status: "failed",
      words: "Cancelling is not set up on this surface.",
    });
  });

  it("refused for a run that has left says so and reads the list again", async () => {
    answer = { after: 0, status: 404 };
    runs = [];
    void inbox.cancel(listed());
    await pass(0);
    expect(shown()).toEqual([]);
    expect(inbox.announcement).toContain("was not cancelled. The run is no longer listed.");
  });

  it("that finds the run merged shows it merged", async () => {
    answer = { after: 0, status: 200, body: { status: "already-merged" } };
    void inbox.cancel(listed());
    await pass(0);
    expect(cancelOf()).toBeUndefined();
    expect(row()?.status).toBe("merged");
    runs = [NEWER, OLDER];
    await pass(6_500);
    expect(shown()).toEqual(["DEMO-0", "DEMO-2"]);
  });
});

describe("a retry", () => {
  it("is still under way after a reload, and ends with its attempt", async () => {
    void inbox.sendRetry(listed(), "Try it another way");
    await pass(500);
    await load();
    expect(retryOf()).toEqual({ status: "sending" });
    runs = [listed({ attempt: 1 })];
    await pass(3_000);
    expect(retryOf()).toBeUndefined();
    expect(posts).toHaveLength(1);
  });

  it("that was refused says why at once and reads the list again", async () => {
    answer = { after: 0, status: 409, body: { reason: "attempt-moved" } };
    const before = reads.length;
    expect(await inbox.sendRetry(listed(), "Try it another way")).toBe(false);
    await pass(0);
    expect(retryOf()).toEqual({
      status: "failed",
      words: "This run changed since you opened it. Close and reopen it.",
    });
    expect(reads).toHaveLength(before + 1);
    inbox.clearRetryFailure(listed());
    await pass(0);
    expect(retryOf()).toBeUndefined();
  });

  it("whose answer was lost was queued if its attempt left the list", async () => {
    answer = { after: 0, lost: true };
    const sent = inbox.sendRetry(listed(), "Try it another way");
    await pass(500);
    inbox.clearRetryFailure(listed());
    await pass(0);
    expect(retryOf()).toEqual({ status: "sending" });
    runs = [];
    await pass(3_000);
    expect(await sent).toBe(true);
    expect(retryOf()).toBeUndefined();
  });

  it.each([500, 502])(
    "answered %i says at once it was not sent, though the list cannot be read, and keeps its note",
    async (status) => {
      answer = { after: 0, status };
      readable = false;
      const before = reads.length;
      inbox.setDraft("run-1", "Try it another way");
      const sent = inbox.sendRetry(listed(), "Try it another way");
      await pass(0);
      expect(await sent).toBe(false);
      expect(retryOf()).toEqual({
        status: "failed",
        words: "The retry could not be sent. Your note is kept.",
      });
      expect(inbox.draftOf("run-1")).toBe("Try it another way");
      expect(reads).toHaveLength(before + 1);
    },
  );

  it("whose server failed though it was queued leaves the list with its attempt", async () => {
    answer = { after: 0, status: 500 };
    runs = [];
    void inbox.sendRetry(listed(), "Try it another way");
    await pass(0);
    expect(shown()).toEqual([]);
  });

  it("sent again after one that was queued all the same counts as queued", async () => {
    answer = { after: 0, status: 500 };
    void inbox.sendRetry(listed(), "Try it another way");
    await pass(0);
    answer = { after: 0, status: 200, body: { status: "already-retried", attempt: 1 } };
    const sent = inbox.sendRetry(listed(), "Try it another way");
    await pass(0);
    expect(await sent).toBe(true);
    expect(retryOf()).toEqual({ status: "sending" });
    expect(inbox.announcement).toBe("Retry queued for DEMO-1 in acme/widgets.");
  });

  it("that is queued stays under way until its attempt leaves, so it is not sent twice", async () => {
    answer = { after: 0, status: 200 };
    inbox.setDraft("run-1", "Try it another way");
    const sent = inbox.sendRetry(listed(), "Try it another way");
    await pass(0);
    expect(await sent).toBe(true);
    expect(inbox.draftOf("run-1")).toBe("");
    expect(await inbox.sendRetry(listed(), "Try it another way")).toBe(false);
    runs = [];
    await pass(3_000);
    expect(retryOf()).toBeUndefined();
    expect(posts).toHaveLength(1);
  });
});
