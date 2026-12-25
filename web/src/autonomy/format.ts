import { type ProjectState, unlistedProject } from "./chosen-project";
import type { Group, MergeState, OpenPR, Phase, Point, PR, Tile } from "./types";

// The model the endpoint names a phase that ran none, or more than one.
export const UNKNOWN_MODEL = "unknown";

// The words of a phase with no model, and the only phase that has a different
// word for it than its own.
const NO_MODEL_WORD: Record<Phase, string> = {
  plan: "no plan stage",
  build: "unknown (mixed or no model)",
  review: "no review",
};

// The words of a model id that are not written with one capital first.
const MODEL_WORDS = new Map([
  ["deepseek", "DeepSeek"],
  ["glm", "GLM"],
  ["gpt", "GPT"],
  ["longcat", "LongCat"],
  ["mimo", "MiMo"],
  ["minimax", "MiniMax"],
]);

// modelKey is a model id without its provider and vendor path and without the "-contributor"
// suffix, as the endpoint names a model: the same model through two providers is one.
function modelKey(id: string): string {
  return id.slice(id.lastIndexOf("/") + 1).replace(/-contributor$/, "");
}

// evenTie is the fixed-point text of a value that sits exactly on a tie at the given decimal places
// and whose last kept digit is even, or null. There the endpoint's rounding keeps the digit, where
// JavaScript's rounds it up. A double's exact decimal expansion shows a tie as a 5 and then only
// zeros.
function evenTie(points: number, places: number): string | null {
  const [integer = "", fraction = ""] = points.toFixed(20).split(".");
  const kept = fraction.slice(0, places);
  const last = Number((integer + kept).slice(-1));
  if (!/^50*$/.test(fraction.slice(places)) || last % 2 !== 0) {
    return null;
  }
  return places > 0 ? `${integer}.${kept}` : integer;
}

// percent prints a fraction as the endpoint prints a rate, to one decimal, a tie
// to the even tenth: 0.0625 is "6.2%", as the endpoint's own text for it is. The
// page prints the endpoint's text wherever it has one; this words a figure the
// endpoint serves only as a number.
export function percent(fraction: number): string {
  const points = fraction * 100;
  return `${evenTie(points, 1) ?? points.toFixed(1)}%`;
}

// wholePercent prints a fraction as a whole percentage, a tie to the even
// point: 0.625 is "62%", as the endpoint's own text for a cache share is, and
// not the 63% JavaScript's rounding gives.
export function wholePercent(fraction: number): string {
  const points = fraction * 100;
  return `${evenTie(points, 0) ?? Math.round(points)}%`;
}

// whole prints a fraction as a percentage without a decimal it does not have: "10%".
export function whole(fraction: number): string {
  return `${Math.round(fraction * 1000) / 10}%`;
}

// guidelineOf is the figure a rate is shown against, as a fraction, from the endpoint's own text
// for it: "20.0%" is 0.2.
export function guidelineOf(text: string): number {
  return Number.parseFloat(text) / 100;
}

// servedRate is a rate as the endpoint prints it, or the page's words where the
// figure is null: a group of no PRs, or a window with no agent lines.
export function servedRate(text: string | null, value: number | null, words: string): string {
  return text === null || value === null ? words : text;
}

export const NO_RATE = "no rate";

// NO_AGENT_LINES is what the endpoint prints for a rate over none of the agent's
// lines.
const NO_AGENT_LINES = "no agent lines";

// tooFewForSpread is whether a group has a rate but no median, for want of PRs.
export function tooFewForSpread(group: Group): boolean {
  return group.median === null && group.agent_lines > 0;
}

// spreadText is a group's median or p90 as the endpoint prints it. Where it
// served none, the cell counts the group's PRs if it has a rate, else says it has none.
export function spreadText(text: string | null, group: Group): string {
  if (text !== null) {
    return text;
  }
  return tooFewForSpread(group) ? prsWord(group.prs) : NO_RATE;
}

export function count(value: number): string {
  return value.toLocaleString("en-US");
}

// prsWord counts PRs: "1 PR", "30 PRs".
export function prsWord(prs: number): string {
  return `${prs} PR${prs === 1 ? "" : "s"}`;
}

// isPrsWord is whether a text is a PR count as prsWord words it.
export function isPrsWord(text: string): boolean {
  return text === prsWord(Number.parseInt(text, 10));
}

// utcDay is the UTC date of a timestamp, month then day: "10-17".
export function utcDay(timestamp: string | number): string {
  return new Date(timestamp).toISOString().slice(5, 10);
}

// modelName is a model's name built from its id, so a model the catalogue gains needs no entry
// here: "opencode-go/glm-5.4" reads GLM 5.4, and a version written "5-5" reads 5.5.
export function modelName(id: string): string {
  return modelKey(id)
    .replace(/(?<=-\d{1,2})-(?=\d{1,2}(-|$))/g, ".")
    .split("-")
    .map((word) => MODEL_WORDS.get(word) ?? word.charAt(0).toUpperCase() + word.slice(1))
    .join(" ");
}

// phaseWord is what a phase's group is called: the model, or the words for a phase that has none.
export function phaseWord(phase: Phase, model: string): string {
  return model === UNKNOWN_MODEL ? NO_MODEL_WORD[phase] : modelName(model);
}

// reasonText is what the endpoint's reason token says about the switch, or about
// the rate where the token is the rate's own. The rate is a guideline: it turns
// nothing off.
export function reasonText(reason: string): string {
  switch (reason) {
    case "on":
      return "The rewrite rate is within the guideline.";
    case "switch-off":
      return "The owner's switch is off.";
    case "switch-unread":
      return "The auto-merge settings could not be read.";
    case "escaped":
      return "An auto-merged PR escaped the owner's read.";
    case "too-few-measured":
      return "Too few merged PRs are measured, or one carries an unmeasured commit.";
    case "no-agent-lines":
      return "The measured PRs carry no agent lines, so there is no rate.";
    case "above-guideline":
      return "The trailing rate is above the guideline.";
    case "evidence-unread":
      return "The measured merges could not be read.";
    default:
      return reason;
  }
}

/** rateMissing words why the rate cannot be computed, or is empty where the reason is not one of those. */
function rateMissing(merge: MergeState, reason: string): string {
  switch (reason) {
    case "too-few-measured":
      return `the rate cannot be computed: fewer than ${merge.window} merged PRs are measured`;
    case "no-agent-lines":
      return "the rate cannot be computed: the measured PRs carry no agent lines";
    case "evidence-unread":
      return "the rate cannot be computed: the measured merges could not be read";
    default:
      return "";
  }
}

/**
 * rateAgainstGuideline words the trailing rate over the merged PRs beside where it sits against
 * the 20% guideline, or why it cannot be computed. The guideline blocks nothing, so the words never
 * say the rate holds a merge.
 */
function rateAgainstGuideline(merge: MergeState): string {
  const missing = rateMissing(merge, merge.rate_reason);
  if (missing !== "") {
    return missing;
  }
  const guideline = whole(guidelineOf(merge.guideline));
  const place = isRed(guidelineOf(merge.rate_value), guidelineOf(merge.guideline))
    ? "above"
    : "within";
  return `${merge.rate_value} rewrite rate over the last ${merge.window} merged PRs, ${place} the ${guideline} guideline`;
}

// offCause words what turns auto-merge off for scope, or null for a reason it does not know.
function offCause(
  merge: MergeState,
  reason: string,
  scope: "any project" | "this project",
): string | null {
  switch (reason) {
    case "switch-unread":
      return "the auto-merge settings could not be read";
    case "switch-off":
      return "switched off by you";
    case "repository-off":
      return `not switched on for ${scope}`;
    case "escaped": {
      const until = "auto-merge is off until you switch it on again";
      // "red-main" matches the Go constant EscapeRedMain in internal/dispatcher/measure.go.
      if (merge.escaped_reason === "red-main") {
        // The first red commit on main's first-parent chain is read whenever main is red, so no window applies.
        const revert = merge.escaped_by > 0 ? `; revert #${merge.escaped_by} waits for you` : "";
        return `${merge.escaped_repo}#${merge.escaped_pr} left main failing its required checks${revert}; ${until}`;
      }
      const how =
        merge.escaped_reason === "fixed"
          ? `was named as fixed by #${merge.escaped_by}`
          : "was reverted";
      return `${merge.escaped_repo}#${merge.escaped_pr} ${how} within ${merge.escape_days} days of merging; ${until}`;
    }
    default:
      return null;
  }
}

/**
 * rateLine words the auto-merge state over all projects: what holds auto-merge, and the trailing
 * rate beside where it sits against the guideline. The rate is a guideline and holds nothing.
 */
export function rateLine(merge: MergeState): string {
  const rate = rateAgainstGuideline(merge);
  if (merge.reason === "on") {
    return `On: ${rate}`;
  }
  const cause = offCause(merge, merge.reason, "any project");
  return cause === null ? reasonText(merge.reason) : `Off: ${cause}; ${rate}`;
}

function projectLine(merge: MergeState, own: ProjectState, rateText: string): string {
  const rate = `${rateText} rewrite rate over its last ${merge.window} merged PRs`;
  if (own.effective) {
    return `On: ${rate}`;
  }
  const cause = offCause(merge, own.reason, "this project");
  return cause === null ? `Off: ${rate}` : `Off: ${cause}; ${rate}`;
}

/** projectRateLine words a chosen project's own state and trailing rate, never the pooled rate. */
export function projectRateLine(
  merge: MergeState,
  own: ProjectState,
  tile: Tile | undefined,
): string {
  return projectLine(merge, own, tile === undefined || tile.rate_value === null ? "no" : tile.rate);
}

/** widestProjectLine is the longest line any project can show in this state: its off line at a three-digit rate. */
export function widestProjectLine(merge: MergeState): string {
  return projectLine(merge, unlistedProject(merge), "100.0%");
}

// isRed is whether a rate is strictly above the guideline, which the page draws in red
// beside a triangle and the words.
export function isRed(value: number | null, guideline: number): boolean {
  return value !== null && value > guideline;
}

// windowAboveGuideline is whether a tile's window is full and its rate above the
// guideline: when the page draws that rate in red.
export function windowAboveGuideline(tile: Tile, guideline: number): boolean {
  return tile.prs.length >= tile.asked && isRed(tile.rate_value, guideline);
}

// tileWords is the words under a tile's number: how far a short window got, and
// for the trailing window its place against the guideline. A tile never says more
// than the endpoint served.
export function tileWords(tile: Tile, index: number, guideline: number): string | null {
  if (tile.prs.length < tile.asked) {
    return `${tile.prs.length} of ${tile.asked} PRs`;
  }
  if (index !== 0 || tile.rate_value === null) {
    return null;
  }
  return isRed(tile.rate_value, guideline)
    ? `above ${whole(guideline)}`
    : `at or below ${whole(guideline)}`;
}

// trendWords is a tile's arrow in words, or null where the endpoint served no
// earlier window to compare it with.
export function trendWords(tile: Tile): string | null {
  if (tile.previous_rate_value === null) {
    return null;
  }
  if (tile.trend === "flat") {
    return "flat";
  }
  return `${tile.trend} from ${percent(tile.previous_rate_value)}`;
}

// LINES_NOUN follows a tile's line figures, under them where the tile is narrow.
export const LINES_NOUN = "agent lines";

// linesFigures is a tile's owner lines of its agent lines, "3,440 of 7,982", from
// the rate's own window, or null for a window with no agent lines and so nothing
// to divide.
export function linesFigures(tile: Tile): string | null {
  if (tile.agent_lines === 0) {
    return null;
  }
  return `${count(tile.owner_lines)} of ${count(tile.agent_lines)}`;
}

// The share of a group's lines the owner changed after review, as the three the
// endpoint splits them into.
export const SPLIT_KINDS = ["review-found", "owner-change", "unlabelled"] as const;
type SplitKind = (typeof SPLIT_KINDS)[number];

export function splitOf(group: Group): Record<SplitKind, number> {
  return {
    "review-found": group.review_found_lines,
    "owner-change": group.owner_change_lines,
    unlabelled: group.unlabelled_lines,
  };
}

// noAgentNote says a group's pooled rate carries PRs that had no agent lines.
export function noAgentNote(name: string, group: Group): string | null {
  if (group.no_agent_lines_prs === 0) {
    return null;
  }
  return `${name} pooled includes ${prsWord(group.no_agent_lines_prs)} with no agent lines: ${count(group.no_agent_owner_lines)} owner lines.`;
}

// sumOf is several groups' figures added together: the PR, line and split counts
// summed, and the pooled rate over all of them. It carries no spread, which the
// endpoint reads off the PRs' own rates.
export function sumOf(groups: Group[]): Group {
  const total: Group = {
    prs: 0,
    rate: null,
    rate_value: null,
    median: null,
    median_value: null,
    p90: null,
    p90_value: null,
    agent_lines: 0,
    owner_lines: 0,
    review_found_lines: 0,
    owner_change_lines: 0,
    unlabelled_lines: 0,
    no_agent_lines_prs: 0,
    no_agent_owner_lines: 0,
  };
  for (const group of groups) {
    total.prs += group.prs;
    total.agent_lines += group.agent_lines;
    total.owner_lines += group.owner_lines;
    total.review_found_lines += group.review_found_lines;
    total.owner_change_lines += group.owner_change_lines;
    total.unlabelled_lines += group.unlabelled_lines;
    total.no_agent_lines_prs += group.no_agent_lines_prs;
    total.no_agent_owner_lines += group.no_agent_owner_lines;
  }
  const rate = total.agent_lines > 0 ? total.owner_lines / total.agent_lines : null;
  total.rate_value = rate;
  total.rate = rate === null ? NO_AGENT_LINES : percent(rate);
  return total;
}

// The width a string takes at a size in the page's own faces, estimated from the
// average advance of IBM Plex Sans (0.522 em) and Mono (0.6 em) with the margin
// the drawing keeps for its error, so a label is fitted without measuring a node.
const SANS_ADVANCE = 0.522;
const MONO_ADVANCE = 0.6;
const ESTIMATE_MARGIN = 1.06;

export function textWidth(text: string, size: number, mono = false): number {
  return text.length * size * (mono ? MONO_ADVANCE : SANS_ADVANCE) * ESTIMATE_MARGIN;
}

// wrap breaks text into lines no wider than width, greedily by estimated width.
export function wrap(text: string, size: number, width: number): string[] {
  const lines: string[] = [];
  let line = "";
  for (const word of text.split(" ")) {
    const next = line === "" ? word : `${line} ${word}`;
    if (line !== "" && textWidth(next, size) > width) {
      lines.push(line);
      line = word;
    } else {
      line = next;
    }
  }
  lines.push(line);
  return lines;
}

// referenceLabel names the reference line at the guideline.
export function referenceLabel(guideline: number): string {
  return `${whole(guideline)}: the guideline`;
}

// seriesLabel is the one sentence a screen reader gets for the trend, naming
// the open PRs after the latest rate; the Data table lists every measured figure.
export function seriesLabel(series: Point[], open: OpenPR[] = []): string {
  const last = series[series.length - 1];
  const latest = last === undefined || last.rate_value === null ? "" : `, latest ${last.rate}`;
  const opens =
    open.length === 0
      ? ""
      : ` Open, not in the rate: ${open.map((pr) => `#${pr.pr}, ${pr.rate} so far`).join("; ")}.`;
  return `Rolling rewrite rate after each of the last ${series.length} merged PRs${latest}.${opens} The Data section lists every figure.`;
}

// lastPrRepo names the repository of the last-PR tile's PR where the merged PRs span
// more than one, since its number alone does not say which. The newest PR leads the list.
export function lastPrRepo(prs: PR[], pr: number): string | null {
  const newest = prs[0];
  if (newest?.pr !== pr || new Set(prs.map((merged) => merged.repo)).size < 2) {
    return null;
  }
  return newest.repo;
}
