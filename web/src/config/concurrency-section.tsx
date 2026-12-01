import type { Read } from "../stats/use-read";
import { InfoButton } from "./info-button";
import { PollEvery } from "./poll-every";
import {
  MAX_REVIEW_WIP,
  MIN_REVIEW_WIP,
  belowRunsWords,
  correctionWords,
  inReviewWipRange,
  parsedReviewWip,
} from "./review-wip";
import { Stepper } from "./stepper";
import type { ConfigView, PollIntervalView, RunsPerRepoView } from "./types";

const POLL_LABEL_ID = "config-poll-every";
const REVIEW_WIP_LABEL_ID = "config-review-wip";
const REVIEW_WIP_HELP_ID = "config-review-wip-help";
const REVIEW_WIP_NOTE_ID = "config-review-wip-note";

type ConcurrencySectionProps = {
  config: Read<ConfigView>;
  runsPerRepo: Read<RunsPerRepoView>;
  pollInterval: Read<PollIntervalView>;
  // The Review WIP text the stepper shows, null until it is read.
  reviewWip: string | null;
  // The minutes the Poll every control shows, null until the interval is read.
  pollMinutes: number | null;
  disabled: boolean;
  onReviewWip: (text: string) => void;
  onPollChoose: (minutes: number) => void;
};

// The figures a row shows, once both reads have answered.
type Limits = {
  view: ConfigView;
  runsPerRepo: number;
};

type Row = {
  label: string;
  value: (limits: Limits) => string;
  note?: string;
  about?: string;
};

const ROWS: readonly Row[] = [
  {
    label: "Runs per repo",
    value: ({ runsPerRepo }) => `${runsPerRepo}`,
    about:
      "Up to this many runs in one repository at once; runs whose planned files overlap never run together.",
  },
  {
    label: "GitHub job limit",
    value: ({ view }) => `${view.concurrency.platform_cap}`,
    note: "shared with CI",
  },
];

/**
 * ConcurrencySection shows the limits admission runs under. Review WIP and Poll every are the
 * owner's, saved by the page's SAVE. Runs per repo is saved in the owner database but read-only
 * on this page, and the GitHub job limit is the dispatcher's own. A Review WIP below Runs per
 * repo is a warning, not a refusal; one outside its bounds is refused.
 */
export function ConcurrencySection({
  config,
  runsPerRepo,
  pollInterval,
  reviewWip,
  pollMinutes,
  disabled,
  onReviewWip,
  onPollChoose,
}: ConcurrencySectionProps) {
  const reads = [config, runsPerRepo, pollInterval];
  const limits =
    config.status === "ready" && runsPerRepo.status === "ready"
      ? { view: config.body, runsPerRepo: runsPerRepo.body.runs_per_repo }
      : null;
  const failed = reads.some((read) => read.status === "error");
  // A failed read is the answer, even while another is still pending.
  const loading = !failed && reads.some((read) => read.status === "loading");
  const parsed = reviewWip === null ? null : parsedReviewWip(reviewWip);
  const inRange = reviewWip !== null && inReviewWipRange(reviewWip);
  const correction = reviewWip === null ? null : correctionWords(reviewWip);
  const perRepo = limits?.runsPerRepo ?? null;
  const below =
    parsed !== null && perRepo !== null && inRange && parsed < perRepo
      ? belowRunsWords(parsed, perRepo)
      : null;
  const describedBy =
    correction === null && below === null
      ? REVIEW_WIP_HELP_ID
      : `${REVIEW_WIP_HELP_ID} ${REVIEW_WIP_NOTE_ID}`;

  // stepReviewWip steps the field by one, staging the number as text.
  function stepReviewWip(n: number) {
    onReviewWip(String(n));
  }
  return (
    <section
      aria-labelledby="config-concurrency"
      aria-busy={loading}
      className="border-t border-hair pt-3.5 pb-5 text-label leading-5"
    >
      <h2
        id="config-concurrency"
        className="flex min-h-11 items-center text-body font-semibold text-ink"
      >
        Concurrency
      </h2>
      {loading && (
        <p role="status" className="text-ink2">
          Reading the concurrency…
        </p>
      )}
      {failed && (
        <p role="alert" className="text-ink2">
          The concurrency could not be read.
        </p>
      )}
      {!failed && !loading && (
        <p className="text-ink2">Review WIP, Runs per repo and Poll every are saved settings.</p>
      )}
      {!failed && (
        <dl className="mt-1.5 space-y-1.5">
          {/* Review WIP is the owner's stepper; its helper and any warning sit under the row. */}
          <div className="relative grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4">
            <dt id={REVIEW_WIP_LABEL_ID} className="text-ink2">
              Review WIP
            </dt>
            <dd className="justify-self-end">
              {reviewWip !== null && (
                <Stepper
                  value={parsed}
                  text={reviewWip}
                  min={MIN_REVIEW_WIP}
                  max={MAX_REVIEW_WIP}
                  labelledBy={REVIEW_WIP_LABEL_ID}
                  describedBy={describedBy}
                  moreName="More open PRs"
                  fewerName="Fewer open PRs"
                  disabled={disabled}
                  onChange={stepReviewWip}
                  onType={onReviewWip}
                />
              )}
            </dd>
            <dd id={REVIEW_WIP_HELP_ID} className="col-span-2 text-muted">
              open PRs before new runs wait
            </dd>
            {below !== null && (
              <dd id={REVIEW_WIP_NOTE_ID} className="col-span-2 text-defer">
                {below}
              </dd>
            )}
            {correction !== null && (
              <dd id={REVIEW_WIP_NOTE_ID} className="col-span-2 text-stop">
                {correction}
              </dd>
            )}
          </div>
          {ROWS.map((row) => (
            <div key={row.label} className="relative grid grid-cols-[minmax(0,1fr)_auto] gap-x-4">
              <dt className="text-ink2">{row.label}</dt>
              {/* A value's place is held while it loads. */}
              <dd className="min-w-[2ch] text-right font-semibold text-ink">
                {limits === null ? "" : row.value(limits)}
                {row.about !== undefined && (
                  <InfoButton name={`About ${row.label.toLowerCase()}`} text={row.about} />
                )}
              </dd>
              {row.note !== undefined && <dd className="col-span-2 text-muted">{row.note}</dd>}
            </div>
          ))}
          {/* The control wraps under its label where the row cannot hold both. */}
          <div className="flex flex-wrap items-center justify-between gap-x-4">
            <dt id={POLL_LABEL_ID} className="text-ink2">
              Poll every
            </dt>
            <dd className="ml-auto">
              <PollEvery
                labelledBy={POLL_LABEL_ID}
                value={pollMinutes}
                disabled={disabled}
                onChoose={onPollChoose}
              />
            </dd>
          </div>
        </dl>
      )}
    </section>
  );
}
