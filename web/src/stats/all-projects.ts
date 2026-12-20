import { guidelineOf, whole } from "../autonomy/format";
import { describeNoTouch, type NoTouch } from "./no-touch";
import type { StatsAutonomy } from "./rewrite-line";
import { describeRunSuccess, type RunSuccess } from "./run-success";
import type { TargetView } from "./target-rate";
import type { Read } from "./use-read";

const TOO_FEW = "Too few";
const NOT_READ = "Not read";

/** One summary row: what it measures, its figure and what the figure is held to. */
export type SummaryRow = { label: string; figure: string; against: string | null };

function targetRow(label: string, view: TargetView): SummaryRow {
  return { label, figure: view.figure ?? TOO_FEW, against: view.target };
}

function rowFor<T>(read: Read<T>, label: string, row: (body: T) => SummaryRow): SummaryRow | null {
  if (read.status === "loading") {
    return null;
  }
  return read.status === "error" ? { label, figure: NOT_READ, against: null } : row(read.body);
}

function rewriteRow({ auto_merge }: StatsAutonomy): SummaryRow {
  const measured = auto_merge.rate_value.endsWith("%");
  return {
    label: "Rewrite rate",
    figure: measured ? auto_merge.rate_value : TOO_FEW,
    against: `guideline ${whole(guidelineOf(auto_merge.guideline))}`,
  };
}

/**
 * summaryRows words the three pooled reads as the card's rows, or null while any is still out, so
 * the card draws all three at once.
 */
export function summaryRows(
  success: Read<RunSuccess>,
  touch: Read<NoTouch>,
  rewrite: Read<StatsAutonomy>,
): SummaryRow[] | null {
  const rows = [
    rowFor(success, "Run success", (body) => targetRow("Run success", describeRunSuccess(body))),
    rowFor(touch, "No-touch merges", (body) => targetRow("No-touch merges", describeNoTouch(body))),
    rowFor(rewrite, "Rewrite rate", rewriteRow),
  ];
  return rows.every((row) => row !== null) ? (rows as SummaryRow[]) : null;
}
