import type { Read } from "../stats/use-read";
import { MIN_RUNS_AT_ONCE, noteWords } from "./runs-at-once";
import type { RunsAtOnceView } from "./runs-at-once";
import { Stepper } from "./stepper";

const TITLE_ID = "config-runs-at-once";
const SENTENCE_ID = "config-runs-at-once-says";

type RunsAtOnceSectionProps = {
  read: Read<RunsAtOnceView>;
  // The saved N's view: the read's answer, or the answer to the last save.
  view: RunsAtOnceView | null;
  // The N the stepper shows, null until N is read.
  value: number | null;
  disabled: boolean;
  onChange: (n: number) => void;
};

/**
 * RunsAtOnceSection is the owner's N: the name with its stepper, what N is, then the N the
 * concurrency rule recommends and why. The stepper saves nothing; the page's one SAVE saves it.
 */
export function RunsAtOnceSection({
  read,
  view,
  value,
  disabled,
  onChange,
}: RunsAtOnceSectionProps) {
  const r = view?.recommendation ?? null;
  return (
    <section
      aria-labelledby={TITLE_ID}
      aria-busy={read.status === "loading"}
      className="border-t border-hair pt-3.5 pb-5 text-label leading-5"
    >
      <div className="flex min-h-11 items-center justify-between gap-3">
        <h2 id={TITLE_ID} className="min-w-0 text-body font-semibold text-ink">
          Runs at once (N)
        </h2>
        {view !== null && value !== null && (
          <Stepper
            value={value}
            min={MIN_RUNS_AT_ONCE}
            max={view.max}
            labelledBy={TITLE_ID}
            describedBy={SENTENCE_ID}
            moreName="More runs at once"
            fewerName="Fewer runs at once"
            disabled={disabled}
            onChange={onChange}
          />
        )}
      </div>
      {read.status === "loading" && (
        <p role="status" className="text-ink2">
          Reading runs at once…
        </p>
      )}
      {read.status === "error" && (
        <p role="alert" className="text-ink2">
          Runs at once could not be read.
        </p>
      )}
      {view !== null && (
        <>
          <p id={SENTENCE_ID} className="mt-px text-ink">
            The most runs in flight at once, across every project.
          </p>
          <p className="mt-0.75 leading-4.5 text-ink2">
            {r === null
              ? "The recommendation could not be read."
              : noteWords(r, view.runs_at_once, view.max)}
          </p>
        </>
      )}
    </section>
  );
}
