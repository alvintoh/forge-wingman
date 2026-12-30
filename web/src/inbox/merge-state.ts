import { useCallback, useEffect, useRef, useState } from "react";
import { postJSON } from "../post-json";
import type { InboxRun } from "./run";

const MERGED_HOLD_MS = 3_000;
// A remembered merge is forgotten after this long with no result, so it cannot outlive its run.
export const REMEMBER_MS = 2 * 60_000;

const MERGE_KEY = "forge-wingman.inbox.merges";

// Why a merge the server refused with 409 cannot go ahead; a retry cannot change any of them.
const refusalWords: Record<string, string> = {
  cancelled: "This run was cancelled.",
  "no-pull-request": "This run has no pull request to merge.",
  "not-open": "The pull request is no longer open.",
  draft: "The pull request is still a draft.",
  "head-moved": "The pull request has new commits since this list was read.",
  "unconfirmed-decision": "The run's decision is not confirmed yet.",
  "checks-not-green": "The checks are not green.",
};

export function isRefusal(body: unknown): body is { reason: string; detail?: string } {
  return (
    typeof body === "object" &&
    body !== null &&
    "reason" in body &&
    typeof body.reason === "string" &&
    (!("detail" in body) || typeof body.detail === "string")
  );
}

// What a row shows once its MERGE PR is confirmed. sha is the head commit the owner confirmed.
export type RowState =
  | { status: "merging"; sha: string }
  | { status: "merged" }
  | { status: "failed"; words: string; sha: string; retry: boolean };

type Failure = { words: string; retry: boolean; githubRefused?: boolean };

// failureOf words a merge that did not go through. 409 is the server's refusal; 502 is GitHub not
// being asked; the rest is the surface itself. retry says whether sending it again can change the
// answer.
async function failureOf(response: Response): Promise<Failure> {
  if (response.status === 409) {
    const body: unknown = await response.json().catch(() => null);
    if (isRefusal(body) && body.reason === "github-refused") {
      const words = body.detail
        ? `GitHub refused the merge: ${body.detail}`
        : "GitHub refused the merge.";
      return { words, retry: true, githubRefused: true };
    }
    const words: string | undefined = isRefusal(body) ? refusalWords[body.reason] : undefined;
    if (words !== undefined) {
      return { words, retry: false };
    }
    return {
      words: isRefusal(body) ? `The merge was refused: ${body.reason}.` : "The merge was refused.",
      retry: false,
    };
  }
  if (response.status === 404) {
    return { words: "This run is no longer listed.", retry: false };
  }
  if (response.status === 503) {
    return { words: "Merging is not set up on this surface.", retry: false };
  }
  if (response.status === 502) {
    return { words: "GitHub could not be asked. Try again.", retry: true };
  }
  return { words: "The merge was not made. Try again.", retry: true };
}

// A remembered merge: its row state, when it is forgotten, and the metadata a page load needs to
// resume a merge still in flight.
type MergeEntry = {
  state: RowState;
  expiresAt: number;
  holdUntil?: number;
  ticket: string;
  repo: string;
  attempt: number;
};

function isRowState(value: unknown): value is RowState {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const state = value as Record<string, unknown>;
  if (state.status === "merging") {
    return typeof state.sha === "string";
  }
  if (state.status === "merged") {
    return true;
  }
  if (state.status === "failed") {
    return (
      typeof state.words === "string" &&
      typeof state.sha === "string" &&
      typeof state.retry === "boolean"
    );
  }
  return false;
}

function isMergeEntry(value: unknown): value is MergeEntry {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const entry = value as Record<string, unknown>;
  return (
    isRowState(entry.state) &&
    typeof entry.expiresAt === "number" &&
    Number.isFinite(entry.expiresAt) &&
    (entry.holdUntil === undefined ||
      (typeof entry.holdUntil === "number" && Number.isFinite(entry.holdUntil))) &&
    typeof entry.ticket === "string" &&
    typeof entry.repo === "string" &&
    typeof entry.attempt === "number" &&
    Number.isInteger(entry.attempt)
  );
}

type RememberedStore = {
  getItem: (key: string) => string | null;
  setItem: (key: string, value: string) => void;
  removeItem: (key: string) => void;
};

const memory = new Map<string, string>();
const memoryStore: RememberedStore = {
  getItem: (key) => memory.get(key) ?? null,
  setItem: (key, value) => {
    memory.set(key, value);
  },
  removeItem: (key) => {
    memory.delete(key);
  },
};

function store(): RememberedStore {
  const scope = globalThis as {
    sessionStorage?: Storage;
    window?: { sessionStorage?: Storage };
  };
  try {
    const current = scope.sessionStorage ?? scope.window?.sessionStorage;
    if (current !== undefined) {
      return current;
    }
  } catch {
    // A browser that refuses the store keeps the memory for this page only.
  }
  return memoryStore;
}

/** readRemembered reads the remembered entries that are still inside their stretch. */
export function readRemembered<T extends { expiresAt: number }>(
  key: string,
  now: number,
  isEntry: (value: unknown) => value is T,
): Record<string, T> {
  let raw: string | null;
  try {
    raw = store().getItem(key);
  } catch {
    return {};
  }
  if (raw === null) {
    return {};
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return {};
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
    return {};
  }
  const out: Record<string, T> = {};
  for (const [id, value] of Object.entries(parsed)) {
    if (isEntry(value) && value.expiresAt > now) {
      out[id] = value;
    }
  }
  return out;
}

/** writeRemembered writes the remembered entries, removing the key once none are left. */
export function writeRemembered<T>(key: string, entries: Record<string, T>): void {
  try {
    if (Object.keys(entries).length === 0) {
      store().removeItem(key);
    } else {
      store().setItem(key, JSON.stringify(entries));
    }
  } catch {
    // A store the browser refuses drops this write.
  }
}

/** RememberedTimers is the pending timeout for each remembered inbox action. */
export type RememberedTimers = Map<string, ReturnType<typeof setTimeout>>;

/** clearRememberedTimer cancels and forgets the timeout a remembered action holds. */
export function clearRememberedTimer(timers: RememberedTimers, id: string) {
  const timer = timers.get(id);
  if (timer !== undefined) {
    clearTimeout(timer);
    timers.delete(id);
  }
}

/** RememberedRequests is the in-flight request for each remembered inbox action. */
export type RememberedRequests = Map<string, { token: number; controller: AbortController }>;

/** abortRememberedRequest aborts and forgets the in-flight request for one action. */
export function abortRememberedRequest(requests: RememberedRequests, id: string) {
  const request = requests.get(id);
  if (request !== undefined) {
    requests.delete(id);
    request.controller.abort();
  }
}

/** useAbortOnUnmount aborts this hook's active requests once it is truly unmounted. */
export function useAbortOnUnmount(
  active: { current: RememberedRequests },
  sending: { current: Set<string> },
): void {
  const mount = useRef(0);
  useEffect(() => {
    const id = ++mount.current;
    return () => {
      void Promise.resolve().then(() => {
        if (mount.current !== id) {
          return;
        }
        for (const request of active.current.values()) {
          request.controller.abort();
        }
        active.current.clear();
        sending.current.clear();
      });
    };
  }, []);
}

function statesOf<Entry extends { state: unknown }>(
  entries: Record<string, Entry>,
): Record<string, Entry["state"]> {
  const states: Record<string, Entry["state"]> = {};
  for (const [id, entry] of Object.entries(entries)) {
    states[id] = entry.state;
  }
  return states;
}

export type RememberedCall = {
  controller: AbortController;
  isCurrent: () => boolean;
  finish: () => void;
};

export type RememberedActions<Entry extends { expiresAt: number; state: unknown }> = {
  entries: { current: Record<string, Entry> };
  states: Record<string, Entry["state"]>;
  active: { current: RememberedRequests };
  put: (id: string, entry: Entry) => void;
  drop: (id: string) => void;
  forget: (id: string) => void;
  scheduleExpiry: (id: string) => void;
  begin: (id: string) => RememberedCall | null;
};

type RememberedOptions<Entry extends { expiresAt: number; state: unknown }> = {
  key: string;
  isEntry: (value: unknown) => value is Entry;
  onRemoved?: (id: string) => void;
};

/** useRemembered holds one action map in sessionStorage with its expiry timers and live request. */
export function useRemembered<Entry extends { expiresAt: number; state: unknown }>(
  options: RememberedOptions<Entry>,
): RememberedActions<Entry> {
  const loaded = useRef<Record<string, Entry> | null>(null);
  if (loaded.current === null) {
    loaded.current = readRemembered(options.key, Date.now(), options.isEntry);
  }
  const initial = loaded.current;
  const entries = useRef<Record<string, Entry>>(initial);
  const [states, setStates] = useState<Record<string, Entry["state"]>>(statesOf(initial));
  const sending = useRef(new Set<string>());
  const active = useRef<RememberedRequests>(new Map());
  const expiries = useRef<RememberedTimers>(new Map());
  const tokens = useRef(0);

  useAbortOnUnmount(active, sending);

  const storeEntries = (next: Record<string, Entry>) => {
    entries.current = next;
    writeRemembered(options.key, next);
    setStates(statesOf(next));
  };

  const drop = (id: string) => {
    clearRememberedTimer(expiries.current, id);
    options.onRemoved?.(id);
    if (!(id in entries.current)) {
      return;
    }
    const next = { ...entries.current };
    delete next[id];
    storeEntries(next);
  };

  const forget = (id: string) => {
    abortRememberedRequest(active.current, id);
    sending.current.delete(id);
    drop(id);
  };

  const scheduleExpiry = (id: string) => {
    clearRememberedTimer(expiries.current, id);
    const remaining = entries.current[id].expiresAt - Date.now();
    const timer = setTimeout(
      () => {
        expiries.current.delete(id);
        forget(id);
      },
      Math.max(0, remaining),
    );
    expiries.current.set(id, timer);
  };

  const put = (id: string, entry: Entry) => {
    storeEntries({ ...entries.current, [id]: entry });
    scheduleExpiry(id);
  };

  const begin = (id: string): RememberedCall | null => {
    if (sending.current.has(id)) {
      return null;
    }
    sending.current.add(id);
    const token = ++tokens.current;
    const controller = new AbortController();
    active.current.set(id, { token, controller });
    return {
      controller,
      isCurrent: () => active.current.get(id)?.token === token,
      finish: () => {
        if (active.current.get(id)?.token === token) {
          active.current.delete(id);
          sending.current.delete(id);
        }
      },
    };
  };

  useEffect(() => {
    writeRemembered(options.key, entries.current);
    for (const id of Object.keys(entries.current)) {
      scheduleExpiry(id);
    }
    return () => {
      for (const timer of expiries.current.values()) {
        clearTimeout(timer);
      }
      expiries.current.clear();
    };
  }, []);

  return { entries, states, active, put, drop, forget, scheduleExpiry, begin };
}

/** retainInboxRuns keeps a merging or merged row that a re-read omitted, until its hold ends. */
export function retainInboxRuns(
  previous: ReadonlyMap<string, InboxRun>,
  runs: readonly InboxRun[],
  rows: Record<string, RowState>,
): InboxRun[] {
  const fresh = new Map(runs.map((run) => [run.run, run]));
  const out: InboxRun[] = [];
  const placed = new Set<string>();
  for (const [id, run] of previous) {
    const current = fresh.get(id);
    if (current !== undefined) {
      out.push(current);
      placed.add(id);
      continue;
    }
    const status = rows[id]?.status;
    if (status === "merging" || status === "merged") {
      out.push(run);
      placed.add(id);
    }
  }
  for (const run of runs) {
    if (!placed.has(run.run)) {
      out.push(run);
    }
  }
  return out;
}

type MergeTarget = { run: string; ticket: string; repo: string; attempt?: number };

export type Merges = {
  // Each row's merge state, keyed by run, so a response only ever writes its own row.
  rows: Record<string, RowState>;
  // The words the live region tells, so a row that leaves with its merge still announces it.
  announcement: string;
  // Tells the live region something; the retries share it.
  announce: (words: string) => void;
  merge: (run: InboxRun, sha: string) => Promise<void>;
  // A cancel that found the PR already merged marks the row merged as well.
  markMerged: (run: { run: string; ticket: string; repo: string; attempt?: number }) => void;
};

type Episode = { words: string; sha: string; retry: boolean };

// useMerges holds the merges made from the list beside the read itself, and remembers them in the
// tab so a merge in flight and the re-read after it outlive the Overview being closed and the page
// being loaded again. runs, when given, is the last inbox read: a remembered merge is dropped once
// that read no longer lists its run on the attempt the merge was sent for.
export function useMerges(refresh: () => void, runs?: readonly InboxRun[]): Merges {
  const holds = useRef<RememberedTimers>(new Map());
  const lost = useRef(new Map<string, Episode>());
  const remembered = useRemembered<MergeEntry>({
    key: MERGE_KEY,
    isEntry: isMergeEntry,
    onRemoved: (id) => {
      clearRememberedTimer(holds.current, id);
      lost.current.delete(id);
    },
  });
  const { entries, states: rows, active, put, forget, scheduleExpiry, begin } = remembered;
  const [announcement, setAnnouncement] = useState("");
  const refreshRef = useRef(refresh);
  refreshRef.current = refresh;

  const scheduleHold = (id: string) => {
    clearRememberedTimer(holds.current, id);
    const entry = entries.current[id];
    if (entry === undefined || entry.state.status !== "merged") {
      return;
    }
    const remaining = (entry.holdUntil ?? Date.now() + MERGED_HOLD_MS) - Date.now();
    if (remaining <= 0) {
      forget(id);
      refreshRef.current();
      return;
    }
    const timer = setTimeout(() => {
      forget(id);
      refreshRef.current();
    }, remaining);
    holds.current.set(id, timer);
  };

  const putEntry = (
    id: string,
    state: RowState,
    meta: {
      ticket: string;
      repo: string;
      attempt: number;
      expiresAt?: number;
      holdUntil?: number;
    },
  ) => {
    if (state.status !== "merging") {
      lost.current.delete(id);
    }
    put(id, {
      state,
      expiresAt: meta.expiresAt ?? Date.now() + REMEMBER_MS,
      ...(meta.holdUntil !== undefined ? { holdUntil: meta.holdUntil } : {}),
      ticket: meta.ticket,
      repo: meta.repo,
      attempt: meta.attempt,
    });
    if (state.status === "merged") {
      scheduleHold(id);
    } else {
      clearRememberedTimer(holds.current, id);
    }
  };

  // startMerge posts the head commit the owner confirmed; the server merges only if it is still the
  // PR's head. A refusal a retry cannot change means the list is stale, so it is read again.
  const startMerge = async (
    target: MergeTarget,
    sha: string,
    options: { expiresAt?: number; resumed?: boolean } = {},
  ): Promise<void> => {
    const id = target.run;
    const call = begin(id);
    if (call === null) {
      return;
    }
    const attempt = target.attempt ?? 0;
    const where = `${target.ticket} in ${target.repo}`;
    lost.current.delete(id);
    putEntry(
      id,
      { status: "merging", sha },
      { ticket: target.ticket, repo: target.repo, attempt, expiresAt: options.expiresAt },
    );
    setAnnouncement(`Merging ${where}.`);
    const settleMerged = () => {
      putEntry(
        id,
        { status: "merged" },
        {
          ticket: target.ticket,
          repo: target.repo,
          attempt,
          expiresAt: Date.now() + REMEMBER_MS,
          holdUntil: Date.now() + MERGED_HOLD_MS,
        },
      );
      setAnnouncement(`Merged ${where}.`);
    };
    try {
      const response = await postJSON(
        `/api/runs/${encodeURIComponent(id)}/merge`,
        { expected_head_sha: sha },
        call.controller.signal,
      );
      if (!call.isCurrent()) {
        return;
      }
      if (response.ok) {
        settleMerged();
        return;
      }
      let failure = await failureOf(response);
      if (!call.isCurrent()) {
        return;
      }
      if (options.resumed === true && failure.githubRefused === true) {
        try {
          const verify = await postJSON(
            `/api/runs/${encodeURIComponent(id)}/merge`,
            { expected_head_sha: sha },
            call.controller.signal,
          );
          if (!call.isCurrent()) {
            return;
          }
          if (verify.ok) {
            settleMerged();
            return;
          }
          const verified = await failureOf(verify);
          if (!call.isCurrent()) {
            return;
          }
          failure = verified;
        } catch {
          if (!call.isCurrent() || call.controller.signal.aborted) {
            return;
          }
        }
      }
      putEntry(
        id,
        { status: "failed", words: failure.words, sha, retry: failure.retry },
        {
          ticket: target.ticket,
          repo: target.repo,
          attempt,
          expiresAt: Date.now() + REMEMBER_MS,
        },
      );
      setAnnouncement(`${where} was not merged. ${failure.words}`);
      refreshRef.current();
    } catch (err: unknown) {
      if (!call.isCurrent() || call.controller.signal.aborted) {
        return;
      }
      console.error("mergeNotMade", err);
      const words = "The merge could not be sent. Try again.";
      lost.current.set(id, { words, sha, retry: true });
      refreshRef.current();
    } finally {
      call.finish();
    }
  };

  const merge = useCallback((run: InboxRun, sha: string) => startMerge(run, sha), []);

  const markMerged = useCallback(
    (run: { run: string; ticket: string; repo: string; attempt?: number }) => {
      if (entries.current[run.run]?.state.status === "merged") {
        return;
      }
      putEntry(
        run.run,
        { status: "merged" },
        {
          ticket: run.ticket,
          repo: run.repo,
          attempt: run.attempt ?? 0,
          expiresAt: Date.now() + REMEMBER_MS,
          holdUntil: Date.now() + MERGED_HOLD_MS,
        },
      );
    },
    [],
  );

  useEffect(() => {
    for (const id of Object.keys(entries.current)) {
      const entry = entries.current[id];
      if (entry !== undefined && entry.state.status === "merged") {
        scheduleHold(id);
      }
    }
    return () => {
      for (const timer of holds.current.values()) {
        clearTimeout(timer);
      }
      holds.current.clear();
    };
  }, []);

  useEffect(() => {
    if (runs === undefined) {
      return;
    }
    const listed = new Map(runs.map((run) => [run.run, run]));
    for (const [id, entry] of Object.entries(entries.current)) {
      const listedRun = listed.get(id);
      const matches = listedRun !== undefined && (listedRun.attempt ?? 0) === entry.attempt;
      if (!matches) {
        if (entry.state.status === "merging" && active.current.has(id)) {
          continue;
        }
        if (entry.state.status === "merged" && Date.now() < (entry.holdUntil ?? 0)) {
          scheduleHold(id);
          continue;
        }
        forget(id);
        continue;
      }
      scheduleExpiry(id);
      const episode = lost.current.get(id);
      if (episode !== undefined && entry.state.status === "merging") {
        putEntry(
          id,
          { status: "failed", words: episode.words, sha: episode.sha, retry: episode.retry },
          {
            ticket: entry.ticket,
            repo: entry.repo,
            attempt: entry.attempt,
            expiresAt: Date.now() + REMEMBER_MS,
          },
        );
        setAnnouncement(`${entry.ticket} in ${entry.repo} was not merged. ${episode.words}`);
        continue;
      }
      if (entry.state.status === "merged") {
        scheduleHold(id);
      } else if (entry.state.status === "merging" && !active.current.has(id)) {
        // Resume only while the list still shows this run on the attempt the merge was sent for.
        void startMerge(
          {
            run: id,
            ticket: entry.ticket,
            repo: entry.repo,
            attempt: entry.attempt,
          },
          entry.state.sha,
          { expiresAt: entry.expiresAt, resumed: true },
        );
      }
    }
  }, [runs]);

  return { rows, announcement, announce: setAnnouncement, merge, markMerged };
}
