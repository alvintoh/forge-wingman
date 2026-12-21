import { useState } from "react";
import { LabelledSection } from "../labelled-section";
import { DataSection } from "../autonomy/data-table";
import { isAutonomy, isRewrite } from "../autonomy/guard";
import { RewriteFigures } from "../autonomy/rewrite-section";
import { scopeOf, useScopedFigures } from "../autonomy/scoped-figures";
import { MergeStatusCard } from "../autonomy/status-card";
import { pageTitleClass } from "../page-title";
import { useKnownProject } from "../project-filter";
import { ProjectFilterColumn } from "../project-filter-card";
import { ProjectFilterDisclosure } from "../project-filter-disclosure";
import { displayName, useProjects } from "../project-list";
import { ProjectsPanels } from "../projects";
import { useRead } from "../stats/use-read";

// Every @[51.25rem] on this page is the Overview's split width (pages/overview.tsx). The gaps are
// the drawn ones: the project card's top is the auto-merge card's top, and the rewrite section is
// 10px under the card on a phone and 14px under the lower of the two columns on a desktop. The
// Data section is the last block at every width. The filter card is the desktop's; narrower, the
// filter is a disclosure above the auto-merge card.
const COLUMN = "hidden min-w-0 @[51.25rem]:col-start-2 @[51.25rem]:row-start-1 @[51.25rem]:block";
const STATUS_CELL = "min-w-0 @[51.25rem]:col-start-1 @[51.25rem]:row-start-1";
const DATA_CELL = "mt-10 min-w-0 @[51.25rem]:col-span-2 @[51.25rem]:row-start-3 @[51.25rem]:mt-8";
// The Data section's key for the pooled figures, so choosing a project remounts it and its pager
// returns to the first page. A repository is named owner/name, so this can never be one.
const POOLED = "all";

// Autonomy shows whether an eligible pull request merges itself: the state over
// the trailing window, the rate behind it and the reason, then the rewrite rate
// as charts, then the Data section listing every figure they draw. The switch is
// the owner's setting, set with `runner auto-merge`. A project chosen in the
// filter narrows the rewrite rate and the Data section to it; the state stays
// pooled.
export function Autonomy() {
  const read = useRead("/api/autonomy", isAutonomy, "autonomyNotRead");
  const { state: list, retry } = useProjects();
  const { known, choose } = useKnownProject(list.projects, list.status === "ready");
  const pooled = read.status === "ready" ? read.body : null;
  const chosen = known?.repository ?? null;
  const { shown, busy } = useScopedFigures(chosen, pooled);

  // The body mounts once, as one unit, when every read it draws has answered, so a card arriving
  // late never pushes another down; a later re-read of the list leaves it mounted.
  const [released, setReleased] = useState(false);
  if (
    !released &&
    (read.status === "error" ||
      (pooled !== null && list.status !== "loading" && shown !== null && !busy))
  ) {
    setReleased(true);
  }
  // Label and line both come from the figures on screen, so they name one scope, also while the next is read.
  const figures = shown?.figures;
  const trailing = isRewrite(figures) ? figures.tiles[0] : undefined;
  const projectTile =
    shown?.repo != null && trailing !== undefined
      ? { name: displayName(shown.repo, list.projects), tile: trailing }
      : undefined;
  const mounted = released && pooled !== null && shown !== null;

  return (
    <section className="mx-auto max-w-desk px-padx pt-4 pb-band">
      <h1 className={pageTitleClass}>Autonomy</h1>
      <p className="mt-2 text-body text-ink2">Whether an eligible PR merges itself.</p>
      {/* A failed read leaves no figures to narrow, so the filter is not offered. */}
      {read.status !== "error" && (
        <ProjectFilterDisclosure
          state={list}
          retry={retry}
          known={known}
          onChoose={choose}
          className="mt-6 @[51.25rem]:hidden"
        />
      )}
      {/* The auto-merge card is 16px under the disclosure, or 24px under the line where none is. */}
      <div
        className={`${read.status === "error" ? "mt-6" : "mt-4 @[51.25rem]:mt-6"} grid grid-cols-1 @[51.25rem]:grid-cols-[minmax(0,1fr)_23rem] @[51.25rem]:grid-rows-[auto_auto_auto] @[51.25rem]:gap-x-8`}
      >
        <div className={mounted ? STATUS_CELL : `pb-[13.5px] ${STATUS_CELL}`}>
          {!released && (
            <p role="status">
              {read.status === "loading"
                ? "Reading the auto-merge state…"
                : "Reading the rewrite figures…"}
            </p>
          )}
          {read.status === "error" && <p role="alert">The auto-merge state could not be read.</p>}
          {mounted && (
            <LabelledSection id="autonomy-all-projects" label={projectTile?.name ?? "all projects"}>
              <MergeStatusCard merge={pooled.auto_merge} project={projectTile} />
            </LabelledSection>
          )}
        </div>
        {mounted && (
          <div className="mt-2.5 min-w-0 @[51.25rem]:col-span-2 @[51.25rem]:row-start-2 @[51.25rem]:mt-3.5">
            <RewriteFigures
              figures={shown.figures}
              scope={scopeOf(shown.repo, pooled.rewrite, list.projects)}
              busy={busy}
            />
          </div>
        )}
        {read.status !== "error" &&
          (mounted ? (
            <ProjectFilterColumn
              state={list}
              retry={retry}
              known={known}
              onChoose={choose}
              className={COLUMN}
              captionAbove
            />
          ) : (
            <div className={`mt-[26.5px] ${COLUMN}`}>
              <ProjectsPanels state={list} retry={retry}>
                {null}
              </ProjectsPanels>
            </div>
          ))}
        {mounted && isRewrite(shown.figures) && (
          <DataSection key={shown.repo ?? POOLED} className={DATA_CELL} rewrite={shown.figures} />
        )}
      </div>
    </section>
  );
}
