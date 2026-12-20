import { guidelineOf, reasonText, whole } from "../autonomy/format";
import { isAutonomy, isNumber, isRewrite, isString, shape } from "../autonomy/guard";
import type { AutonomyView } from "../autonomy/types";

/** One repository's own rewrite rate over its trailing merged PRs, served beside a scoped read. */
export type RepoRate = {
  rate_value: string;
  // How many trailing merged PRs the rate covers.
  window: number;
  rate_reason: string;
};

/** The autonomy endpoint's answer as the Rewrite rate card reads it: a scoped read adds the repo's rate. */
export type StatsAutonomy = AutonomyView & { repo_rate?: RepoRate };

const isRepoRate = shape<RepoRate>({
  rate_value: isString,
  window: isNumber,
  rate_reason: isString,
});

/** isStatsAutonomy narrows the endpoint's answer to the auto-merge state and, where served, the repo's rate. */
export function isStatsAutonomy(body: unknown): body is StatsAutonomy {
  return isAutonomy(body) && (!("repo_rate" in body) || isRepoRate(body.repo_rate));
}

/** What the card says under its definition, and whether the key and the phases' models follow it. */
export type RewriteLine = { line: string; models: boolean };

export const REWRITE_NOT_READ = "The rewrite rate could not be read.";

// The sentence names the window and the figure only where the endpoint measured both.
function rateSentence(rate: RepoRate, guideline: string): string {
  const measured = rate.rate_reason === "on" || rate.rate_reason === "above-guideline";
  if (!rate.rate_value.endsWith("%") || !measured) {
    return reasonText(rate.rate_reason);
  }
  return `Rewrite rate over the trailing ${rate.window} merged PRs is ${rate.rate_value}; guideline ${whole(guidelineOf(guideline))}`;
}

/**
 * rewriteLine words the rate for every project, or for the chosen one, which name names, from its own
 * rate: a project with no merged PR says so and draws no models, and a scoped answer without the
 * project's rate is not read.
 */
export function rewriteLine(view: StatsAutonomy, name: string | null): RewriteLine {
  const { guideline } = view.auto_merge;
  if (name === null) {
    return { line: rateSentence(view.auto_merge, guideline), models: true };
  }
  if (isRewrite(view.rewrite) && view.rewrite.prs.length === 0) {
    return { line: `No merged PR for ${name} yet.`, models: false };
  }
  if (view.repo_rate === undefined) {
    return { line: REWRITE_NOT_READ, models: false };
  }
  return { line: rateSentence(view.repo_rate, guideline), models: true };
}
