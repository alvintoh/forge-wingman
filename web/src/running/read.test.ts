import { afterAll, afterEach, beforeEach, describe, expect, it, jest, mock } from "bun:test";
import { hookHost } from "../hook-host";
import type { RunningRead } from "./read";
import type { RunningRun } from "./run";

const host = hookHost();
mock.module("react", () => host.module);
const { useRunning } = await import("./read");

const realFetch = globalThis.fetch;
const realWindow = Reflect.get(globalThis, "window");
const realError = console.error;

const NOW = Date.parse("2026-12-30T01:00:00Z");

function running(over: Partial<RunningRun> = {}): RunningRun {
  return {
    run: "run-1",
    attempt: 2,
    ticket: "DEMO-1",
    repo: "acme/widgets",
    stage: "building",
    claimed_at: "2026-12-30T00:30:00Z",
    title: "",
    limit_minutes: 120,
    ended: false,
    removal: "",
    ...over,
  };
}

// What the surface holds, and how it answers a removal: with a status, or never.
let runs: RunningRun[] = [];
let answer: { after: number; status: number } | "lost" = { after: 0, status: 200 };
let posts: { path: string; body: unknown; keepalive: boolean | undefined }[] = [];
let reads = 0;
let stored = new Map<string, string>();
let read: RunningRead;

async function surface(path: string, init: RequestInit = {}): Promise<Response> {
  if (init.method !== "POST") {
    reads++;
    return new Response(JSON.stringify({ runs, removed: [] }));
  }
  const sent: unknown = JSON.parse(String(init.body));
  posts.push({ path, body: sent, keepalive: init.keepalive });
  const given = answer;
  if (given === "lost") {
    throw new TypeError("Failed to fetch");
  }
  if (given.after > 0) {
    await new Promise((resolve) => setTimeout(resolve, given.after));
  }
  return new Response("{}", { status: given.status });
}

// pass lets ms go by, drawing the hook again as each second's answers land.
async function pass(ms: number) {
  for (let gone = 0; gone <= ms; gone += 500) {
    if (gone > 0) {
      jest.advanceTimersByTime(500);
    }
    for (let turn = 0; turn < 30; turn++) {
      await Promise.resolve();
      read = host.render(() => useRunning());
    }
  }
}

// load is a page load: nothing of the last page is left but the tab's storage.
async function load() {
  jest.clearAllTimers();
  host.reset();
  read = host.render(() => useRunning());
  await pass(0);
}

const standing = () => read.state.runs.map((run) => read.standingOf(run));

beforeEach(async () => {
  jest.useFakeTimers();
  jest.setSystemTime(NOW);
  runs = [running()];
  answer = { after: 0, status: 200 };
  posts = [];
  reads = 0;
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

describe("removing a run", () => {
  it("asks for the attempt on screen, in a request that outlives the page", async () => {
    void read.remove(read.state.runs[0]);
    await pass(0);
    expect(posts).toEqual([
      { path: "/api/runs/run-1/remove", body: { attempt: 2 }, keepalive: true },
    ]);
  });

  it("asks once however often it is pressed, and says Removing at once", async () => {
    answer = { after: 4_000, status: 200 };
    void read.remove(read.state.runs[0]);
    void read.remove(read.state.runs[0]);
    await pass(1_000);
    expect(standing()).toEqual(["removing"]);
    expect(posts).toHaveLength(1);
  });

  it("says Removing after a reload without asking again, then what the list says", async () => {
    answer = { after: 4_000, status: 200 };
    void read.remove(read.state.runs[0]);
    await pass(1_000);
    await load();
    expect(standing()).toEqual(["removing"]);
    runs = [running({ removal: "removing" })];
    await pass(60_000);
    expect(standing()).toEqual(["removing"]);
    runs = [running({ removal: "failed" })];
    await pass(15_000);
    expect(standing()).toEqual(["failed"]);
    expect(posts).toHaveLength(1);
  });

  it("reads the list again until a removed run leaves it, then stops", async () => {
    runs = [running({ removal: "removing" })];
    await load();
    const before = reads;
    await pass(20_000);
    expect(reads).toBeGreaterThan(before);
    runs = [];
    await pass(11_000);
    expect(read.state.runs).toEqual([]);
    const after = reads;
    await pass(60_000);
    expect(reads).toBe(after);
  });

  it("says a request the surface could not record was not made, and asks again when told", async () => {
    answer = { after: 0, status: 500 };
    void read.remove(read.state.runs[0]);
    await pass(500);
    expect(standing()).toEqual(["failed"]);
    answer = { after: 0, status: 200 };
    runs = [running({ removal: "removing" })];
    void read.remove(read.state.runs[0]);
    await pass(500);
    expect(standing()).toEqual(["removing"]);
    expect(posts).toHaveLength(2);
  });

  it("says Removing after a lost answer the surface did record, then what the list says", async () => {
    answer = "lost";
    void read.remove(read.state.runs[0]);
    runs = [running({ removal: "removing" })];
    await pass(60_000);
    expect(standing()).toEqual(["removing"]);
    runs = [running({ removal: "failed" })];
    await pass(11_000);
    expect(standing()).toEqual(["failed"]);
    expect(posts).toHaveLength(1);
  });

  it("says a lost answer the list knows nothing of was not made", async () => {
    answer = "lost";
    void read.remove(read.state.runs[0]);
    await pass(30_000);
    expect(standing()).toEqual(["removing"]);
    await pass(30_000);
    expect(standing()).toEqual(["failed"]);
  });

  it("keeps an attempt's removal off the next attempt", async () => {
    answer = { after: 0, status: 409 };
    void read.remove(read.state.runs[0]);
    runs = [running({ attempt: 3 })];
    await pass(1_000);
    expect(standing()).toEqual([undefined]);
  });
});
