// The share, in whole percent, a recent window is held to.
const RATE_TARGET_PERCENT = 90;

// The entries a window holds before a rate is stated; the endpoints serve no rate under it
// (cmd/surface/run_success.go, cmd/surface/no_touch.go).
const RATE_MIN_COUNT = 20;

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

/** previousLine words the window before the recent one, which holds as many entries as it found. */
export function previousLine(previous: CountedWindow, noun: Noun): string {
  if (previous.count === 0) {
    return `Previous ${noun.many}: none`;
  }
  const label = `Previous ${counted(previous.count, noun)}`;
  const counts = `(${previous.passed} of ${previous.count})`;
  if (previous.rate === null) {
    return `${label}: too few for a rate ${counts}`;
  }
  return `${label}: ${floorPercent(previous.passed, previous.count)} ${counts}`;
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
      rate: `Only ${counted(recent.count, words.noun)} so far; ${RATE_MIN_COUNT} needed for a rate`,
      details: [],
    };
  }
  const onTarget = recent.passed * 100 >= RATE_TARGET_PERCENT * recent.count;
  return {
    state: onTarget ? "on" : "below",
    word: onTarget ? "On target" : "Below target",
    figure: floorPercent(recent.passed, recent.count),
    target: `target ${RATE_TARGET_PERCENT}%`,
    rate: `Over the last ${counted(recent.count, words.noun)} (${recent.passed} of ${recent.count})`,
    details,
  };
}
