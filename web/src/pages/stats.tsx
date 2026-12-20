import { useEffect, useState } from "react";
import { LabelledSection } from "../labelled-section";
import { pageTitleClass } from "../page-title";
import { useKnownProject, useProjectFilter } from "../project-filter";
import { ProjectFilterColumn } from "../project-filter-card";
import { ProjectFilterDisclosure } from "../project-filter-disclosure";
import { displayName, useProjects } from "../project-list";
import { AllProjectsCard } from "../stats/all-projects-card";
import { CacheTable } from "../stats/cache-table";
import { ConcurrencyCard } from "../stats/concurrency-card";
import { isComparison, type RunsState } from "../stats/comparison";
import { NoTouchCard } from "../stats/no-touch-card";
import { RewriteRate } from "../stats/rewrite-rate";
import { RunSuccessCard } from "../stats/run-success-card";

// Statistics shows the run success against its target with the recent runs as the card's last
// section, the no-touch merges against the same target, the rewrite rate, the concurrency and the
// share of each phase's input the provider served from cache, with the project filter that narrows
// them. With a project chosen the page reads every project's first, a summary card and the
// concurrency, the dispatcher's own, then the project's name over its own run success, runs,
// no-touch and rewrite-rate cards.
export function Stats() {
  const [state, setState] = useState<RunsState>({ status: "loading", runs: [] });
  const { state: list, retry } = useProjects();
  const { project } = useProjectFilter();
  const { known, choose } = useKnownProject(list.projects, list.status === "ready");
  // The runs section follows the URL at once, so a project chosen before the list arrives still
  // narrows it; once the list has answered the caption names the project as the list serves it.
  const narrowed = known?.repository ?? project;
  const name = narrowed === null ? null : displayName(narrowed, list.projects);
  // The cached-share block mounts with the project list's first answer and stays, so the filter
  // card's arrival never moves it and a retry of the list never takes the block away.
  const [settled, setSettled] = useState(list.status !== "loading");
  if (!settled && list.status !== "loading") {
    setSettled(true);
  }

  useEffect(() => {
    const controller = new AbortController();

    async function read() {
      const response = await fetch("/api/comparison", { signal: controller.signal });
      if (!response.ok) {
        throw new Error(`the comparison endpoint answered ${response.status}`);
      }
      const body: unknown = await response.json();
      if (!isComparison(body)) {
        throw new Error("the comparison endpoint answered no run list");
      }
      if (controller.signal.aborted) {
        return;
      }
      setState({ status: "ready", runs: body.runs });
    }

    read().catch((err: unknown) => {
      if (controller.signal.aborted) {
        return;
      }
      console.error("comparisonNotRead", err);
      setState({ status: "error", runs: [] });
    });

    return () => controller.abort();
  }, []);

  return (
    <section className="mx-auto max-w-desk px-padx pt-4 pb-band">
      <h1 className={pageTitleClass}>Statistics</h1>
      {/* Narrower than the split, the filter is a disclosure 16px under the title, above
          everything it narrows, and the cards follow 8px under it. */}
      <ProjectFilterDisclosure
        state={list}
        retry={retry}
        known={known}
        onChoose={choose}
        className="mt-4 @[51.25rem]:hidden"
      />
      {/* Two columns once the page's width holds the filter card beside a run history and the
          cache table, at the Overview's 51.25rem, each starting 16px under the title. */}
      <div className="mt-2 grid grid-cols-1 @[51.25rem]:mt-4 @[51.25rem]:grid-cols-[minmax(0,1fr)_23rem] @[51.25rem]:grid-rows-[auto_auto] @[51.25rem]:gap-x-8">
        <div className="flex min-w-0 flex-col gap-y-2 @[51.25rem]:col-start-1 @[51.25rem]:row-start-1 @[51.25rem]:gap-y-4">
          {narrowed === null ? (
            <>
              <RunSuccessCard project={null} name={null} />
              <NoTouchCard project={null} name={null} />
              <RewriteRate project={null} name={null} />
              <ConcurrencyCard />
            </>
          ) : (
            <>
              <AllProjectsCard />
              <ConcurrencyCard />
              <LabelledSection id="stats-project" label={name ?? narrowed}>
                <RunSuccessCard project={narrowed} name={name} />
                <NoTouchCard project={narrowed} name={name} />
                <RewriteRate project={narrowed} name={name} />
              </LabelledSection>
            </>
          )}
        </div>
        {/* The filter card spans both rows so it stays in view beside every card and the cache
            table; its own height keeps it from stretching down the column. */}
        <ProjectFilterColumn
          state={list}
          retry={retry}
          known={known}
          onChoose={choose}
          rowSpan={2}
          className="hidden min-w-0 @[51.25rem]:col-start-2 @[51.25rem]:row-start-1 @[51.25rem]:block"
        />
        {settled && (
          <div className="@[51.25rem]:col-start-1 @[51.25rem]:row-start-2 mt-6">
            <CacheTable state={state} project={project} />
          </div>
        )}
      </div>
    </section>
  );
}
