import type { ReactNode } from "react";
import { captionClass } from "../caption";
import { StatusMark } from "../status-mark";
import type { TargetState, TargetView } from "./target-rate";
import type { Read } from "./use-read";

const WORD_COLOUR = {
  on: "text-ok",
  below: "text-defer",
  few: "text-ink",
} as const satisfies Record<TargetState, string>;

// A status line sits level with the ready card's status word, so loading and failure hold its place.
const STATUS_LINE = "mt-5.25 text-label leading-4.5 text-ink2";

// The word keeps its place without the figure's line, which sets the row's baseline, by taking its
// margin; the mark sits 3px down so its centre is 6px above that baseline.
function ReadyBody({ view }: { view: TargetView }) {
  return (
    <>
      <div
        className={`flex items-baseline justify-between gap-3 ${view.figure === null ? "mt-3.5" : "mt-1"}`}
      >
        <div className="flex min-w-0 items-baseline gap-2">
          <span className="relative top-0.75 inline-flex shrink-0">
            <StatusMark kind={view.state} />
          </span>
          <p className={`min-w-0 text-title leading-6 font-semibold ${WORD_COLOUR[view.state]}`}>
            {view.word}
          </p>
        </div>
        {view.figure !== null && (
          <p
            className={`shrink-0 font-mono text-hero leading-none font-semibold ${WORD_COLOUR[view.state]}`}
          >
            {view.figure}
          </p>
        )}
      </div>
      {view.target !== null && (
        <p className="mt-1.25 text-right text-label leading-3.5 text-ink2">{view.target}</p>
      )}
      <p className={`text-label leading-4.5 text-ink2 ${view.target === null ? "mt-1.75" : ""}`}>
        {view.rate}
      </p>
      {view.details.map((line) => (
        <p key={line} className="mt-1 text-label leading-4.5 text-ink2">
          {line}
        </p>
      ))}
    </>
  );
}

type TargetCardProps<T> = {
  // The heading's id, which names the card.
  id: string;
  caption: string;
  definition: string;
  read: Read<T>;
  describe: (body: T) => TargetView;
  // The ready card's body, drawn unseen while the read is out so the card keeps its height.
  held: TargetView;
  reading: string;
  failed: string;
  // The card's last section, which reads for itself.
  children?: ReactNode;
  // The answer keeps the loading card's height where it is shorter, so a chosen project with too
  // few entries moves nothing under the card when it arrives.
  holdHeight?: boolean;
};

/**
 * TargetCard draws a Statistics card holding a rate to its target: a caption, its definition, then
 * the word, figure and lines once the read answers, or a status line in their place.
 */
export function TargetCard<T>({
  id,
  caption,
  definition,
  read,
  describe,
  held,
  reading,
  failed,
  children,
  holdHeight = false,
}: TargetCardProps<T>) {
  return (
    <section
      aria-labelledby={id}
      aria-busy={read.status === "loading"}
      className="card-frame pt-6 pb-6.5 max-sm:-mx-2.5"
    >
      <h2 id={id} className={`${captionClass} text-ink2`}>
        {caption}
      </h2>
      <p className="mt-2 text-cap leading-4 text-ink2">{definition}</p>
      {read.status === "loading" && (
        <div className="grid">
          <div aria-hidden="true" className="invisible col-start-1 row-start-1">
            <ReadyBody view={held} />
          </div>
          <p role="status" className={`col-start-1 row-start-1 self-start ${STATUS_LINE}`}>
            {reading}
          </p>
        </div>
      )}
      {read.status === "error" && (
        <p role="alert" className={STATUS_LINE}>
          {failed}
        </p>
      )}
      {read.status === "ready" && !holdHeight && <ReadyBody view={describe(read.body)} />}
      {read.status === "ready" && holdHeight && (
        <div className="grid">
          <div aria-hidden="true" className="invisible col-start-1 row-start-1">
            <ReadyBody view={held} />
          </div>
          <div className="col-start-1 row-start-1 self-start">
            <ReadyBody view={describe(read.body)} />
          </div>
        </div>
      )}
      {children}
    </section>
  );
}
