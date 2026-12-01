import { useEffect, useState } from "react";
import { useKnownProject, useProjectFilter } from "../project-filter";
import { ProjectFilterColumn } from "../project-filter-card";
import { useProjects } from "../project-list";
import { CacheTable } from "../stats/cache-table";
import { ConcurrencyCard } from "../stats/concurrency-card";
import { isComparison, type RunsState } from "../stats/comparison";
import { RewriteRate } from "../stats/rewrite-rate";
import { RunSuccessCard } from "../stats/run-success-card";
import { pageTitleClass } from "../page-title";

// Statistics shows the run success against its target with the recent runs as the card's last
// section, the rewrite rate, the concurrency and the share of each phase's input the provider served
// from cache, with the project filter that narrows the runs; the run success and rewrite-rate figures
// stay pooled, and the concurrency is the dispatcher's own.
export function Stats() {
  const [state, setState] = useState<RunsState>({ status: "loading", runs: [] });
  const { state: list, retry } = useProjects();
  const { project } = useProjectFilter();
  const { known, choose } = useKnownProject(list.projects, list.status === "ready");
  // The runs section follows the URL at once, so a project chosen before the list arrives still
  // narrows it; once the list has answered the caption names the project as the list serves it.
  const narrowed = known?.repository ?? project;
  // The cached-share block mounts with the projects column's first answer and stays, so on a phone,
  // where the block sits under the column, the card's arrival never moves it and a retry of the
  // list never takes the block away.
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
      {/* Two columns once the page's width holds the filter card beside a run history, at the
          Overview's 51.25rem. Side by side the projects caption takes the first row alone and each
          column's body starts level in the second, 16px under it; narrower, the bodies stack under
          the title with the filter column last. */}
      <div className="mt-4 mb-8 grid grid-cols-1 @[51.25rem]:grid-cols-[minmax(0,1fr)_23rem] @[51.25rem]:grid-rows-[auto_auto] @[51.25rem]:gap-x-8">
        <div className="flex min-w-0 flex-col gap-y-2 @[51.25rem]:mt-4 @[51.25rem]:gap-y-4 @[51.25rem]:col-start-1 @[51.25rem]:row-start-2">
          <RunSuccessCard project={narrowed} />
          <RewriteRate />
          <ConcurrencyCard />
        </div>
        {/* The filter column's caption and its card take the page's two rows, so the card's top is
            the run history's however the card grows and shrinks. */}
        <ProjectFilterColumn
          state={list}
          retry={retry}
          known={known}
          onChoose={choose}
          className="mt-6 min-w-0 @[51.25rem]:col-start-2 @[51.25rem]:row-start-1 @[51.25rem]:row-span-2 @[51.25rem]:mt-0 @[51.25rem]:grid @[51.25rem]:grid-cols-1 @[51.25rem]:grid-rows-subgrid @[51.25rem]:items-start"
        />
      </div>
      {settled && <CacheTable state={state} project={project} />}
    </section>
  );
}
