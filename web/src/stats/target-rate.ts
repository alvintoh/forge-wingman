// The share, in whole percent, a recent window is held to.
const RATE_TARGET_PERCENT = 90;

// The entries a window holds before a rate is stated; the endpoints serve no rate under it
// (cmd/surface/run_success.go, cmd/surface/no_touch.go).
const RATE_MIN_COUNT = 20;

// The entries the longer window holds when it is full (baselineLimit in cmd/surface/history.go).
const BASELINE_COUNT = 100;

/** A window as a target card counts it: the entries that passed, the entries counted, the rate. */
export type CountedWindow = {
  passed: number;
  count: number;
  // Null while the window holds fewer entries than a rate is stated over.
  rate: number | null;
};

/** How an entry is named: one and many. */
export type Noun = { one: string; many: string };

export type TargetState = "on" | "below" | "few";

/** What a target card draws once its read has answered. */
export type TargetView = {
  state: TargetState;
  word: string;
  figure: string | null;
  target: string | null;
  rate: string;
  details: string[];
};

/** The words a card counts its recent window in. */
type TargetWords = {
  // The flag while the window holds too few entries for a rate.
  few: string;
  // What the recent window counts.
  noun: Noun;
  // What an entry that passed did, as the lines say it: "passed", "merged".
  passed: string;
  // The chosen project as the page names it, or null for every project.
  name: string | null;
};

/**
 * isCountedWindow reports whether a window counts whole entries, passes no more than it counts, and
 * states a rate exactly when it counts enough for one.
 */
export function isCountedWindow({ passed, count, rate }: CountedWindow): boolean {
  if (!Number.isInteger(passed) || !Number.isInteger(count) || passed < 0 || passed > count) {
    return false;
  }
  return rate === null ? count < RATE_MIN_COUNT : count >= RATE_MIN_COUNT && rate >= 0 && rate <= 1;
}

// A whole percent rounded down, so the figure never reads above the rate it states.
function floorPercent(passed: number, count: number): string {
  return `${Math.floor((passed * 100) / count)}%`;
}

function counted(count: number, noun: Noun): string {
  return `${count} ${count === 1 ? noun.one : noun.many}`;
}

/** baselineLine words the longer window, which holds as many entries as it found. */
export function baselineLine(baseline: CountedWindow, noun: Noun, passed: string): string {
  if (baseline.count === 0) {
    return `Last ${BASELINE_COUNT} ${noun.many}: none`;
  }
  const label = `Last ${counted(baseline.count, noun)}`;
  const counts = `${baseline.passed} of ${baseline.count}`;
  if (baseline.rate === null) {
    return `${label}: too few for a rate (${counts})`;
  }
  return `${label}: ${counts} ${passed} (${floorPercent(baseline.passed, baseline.count)})`;
}

// fewLine says how many entries the window holds, for the project where one is chosen, and how many
// a rate needs.
function fewLine(count: number, noun: Noun, name: string | null): string {
  const needed = `${RATE_MIN_COUNT} needed for a rate`;
  if (name === null) {
    return `Only ${counted(count, noun)} so far; ${needed}`;
  }
  if (count === 0) {
    return `No ${noun.one} for ${name} yet; ${needed}`;
  }
  return `Only ${counted(count, noun)} for ${name} so far; ${needed}`;
}

/**
 * describeTarget words a recent window against the target, deciding on target from the raw counts;
 * the details follow only a window that states a rate.
 */
export function describeTarget(
  recent: CountedWindow,
  words: TargetWords,
  details: string[],
): TargetView {
  if (recent.rate === null) {
    return {
      state: "few",
      word: words.few,
      figure: null,
      target: null,
      rate: fewLine(recent.count, words.noun, words.name),
      details: [],
    };
  }
  const onTarget = recent.passed * 100 >= RATE_TARGET_PERCENT * recent.count;
  return {
    state: onTarget ? "on" : "below",
    word: onTarget ? "On target" : "Below target",
    figure: floorPercent(recent.passed, recent.count),
    target: `target ${RATE_TARGET_PERCENT}%`,
    rate: `Last ${counted(recent.count, words.noun)}: ${recent.passed} of ${recent.count} ${words.passed}`,
    details,
  };
}
