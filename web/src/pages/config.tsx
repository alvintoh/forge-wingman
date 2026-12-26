import { useCanGoBack, useNavigate, useRouter } from "@tanstack/react-router";
import { useId } from "react";
import { ActionButton, ButtonPair } from "../action-button";
import { isAutonomy } from "../autonomy/guard";
import type { AutonomyView } from "../autonomy/types";
import { AutoMergeSection } from "../config/auto-merge-section";
import { ConcurrencySection } from "../config/concurrency-section";
import { isModelChoiceView } from "../config/model-choice";
import type { ModelChoiceView } from "../config/model-choice";
import { ModelsSection } from "../config/models-section";
import type { ProjectSwitches } from "../config/project-switches";
import { ProjectWindow } from "../config/project-window";
import { ProjectsSection } from "../config/projects-section";
import { isRunsAtOnceView } from "../config/runs-at-once";
import type { RunsAtOnceView } from "../config/runs-at-once";
import { RunsAtOnceSection } from "../config/runs-at-once-section";
import { canSave, useConfigSave } from "../config/save-state";
import type { ConfigForm } from "../config/save-state";
import {
  avoidsPeak,
  isConfigView,
  isPeakView,
  isPollIntervalView,
  isRunsPerRepoView,
} from "../config/types";
import type { ConfigView, PeakView, PollIntervalView, RunsPerRepoView } from "../config/types";
import { useProjectWindow } from "../config/use-project-window";
import { pageTitleClass } from "../page-title";
import { useProjects } from "../project-list";
import type { ProjectsState } from "../project-list";
import { useRead } from "../stats/use-read";
import type { Read } from "../stats/use-read";

type SettingsCardProps = {
  autonomy: Read<AutonomyView>;
  projects: {
    status: ProjectsState["status"];
    stale: boolean;
    rows: readonly ProjectSwitches[] | null;
    show: (repository: string) => void;
  };
  peak: Read<PeakView>;
  config: Read<ConfigView>;
  choice: Read<ModelChoiceView>;
  runsPerRepo: Read<RunsPerRepoView>;
  runsAtOnce: Read<RunsAtOnceView>;
  pollInterval: Read<PollIntervalView>;
  form: Pick<
    ConfigForm,
    | "shown"
    | "saved"
    | "saving"
    | "toggle"
    | "setModel"
    | "setRunsAtOnce"
    | "setReviewWip"
    | "setPollMinutes"
  >;
};

/** SettingsCard is the page's one card: each section, showing what form holds of its setting. */
export function SettingsCard({
  autonomy,
  projects,
  peak,
  config,
  choice,
  runsPerRepo,
  runsAtOnce,
  pollInterval,
  form,
}: SettingsCardProps) {
  function toggleAutoMerge() {
    form.toggle("autoMerge");
  }

  function toggleAvoidPeak() {
    form.toggle("avoidPeak");
  }

  return (
    <div className="card-frame mt-2">
      <AutoMergeSection
        read={autonomy}
        on={form.shown.autoMerge}
        disabled={form.saving}
        onToggle={toggleAutoMerge}
      />
      <ProjectsSection
        status={projects.status}
        projects={projects.rows}
        mainOff={form.shown.autoMerge === false}
        stale={projects.stale}
        onOpen={projects.show}
      />
      <ModelsSection
        config={config}
        peak={peak}
        choice={choice}
        models={form.shown.models}
        avoidPeak={form.shown.avoidPeak}
        disabled={form.saving}
        onChoose={form.setModel}
        onToggle={toggleAvoidPeak}
      />
      <RunsAtOnceSection
        read={runsAtOnce}
        view={form.saved.runsAtOnce}
        value={form.shown.runsAtOnce}
        disabled={form.saving}
        onChange={form.setRunsAtOnce}
      />
      <ConcurrencySection
        config={config}
        runsPerRepo={runsPerRepo}
        pollInterval={pollInterval}
        reviewWip={form.shown.reviewWip}
        pollMinutes={form.shown.pollMinutes}
        disabled={form.saving}
        onReviewWip={form.setReviewWip}
        onPollChoose={form.setPollMinutes}
      />
    </div>
  );
}

type SavePairProps = {
  form: Pick<ConfigForm, "changed" | "valid" | "saving">;
  statusId: string;
  onBack: () => void;
  onSave: () => void;
};

/** SavePair is the page's one BACK / SAVE pair; SAVE is inactive unless the form may be saved. */
export function SavePair({ form, statusId, onBack, onSave }: SavePairProps) {
  return (
    <ButtonPair
      margin="mt-2.5"
      back={<ActionButton label="BACK" kind="secondary" disabled={form.saving} onClick={onBack} />}
      action={
        <ActionButton
          label="SAVE"
          kind="primary"
          aria-disabled={!canSave(form)}
          aria-describedby={statusId}
          onClick={onSave}
        />
      }
    />
  );
}

/**
 * Configuration holds every setting in one centred column, 598px at most: the auto-merge switch,
 * the projects, each row opening the window that holds and saves that project's own settings, the
 * model of each phase, chosen from a list, with the Avoid peak hours switch, runs at once (N), then
 * the concurrency limits: the Review WIP stepper and Poll every, which the page saves; Runs per repo,
 * saved in the owner database but read-only on this page; and the dispatcher's GitHub job limit. One
 * BACK / SAVE pair ends the page and saves whatever changed on it.
 */
export function Configuration() {
  const autonomy = useRead("/api/autonomy", isAutonomy, "autonomyNotRead");
  const list = useProjects();
  const peak = useRead("/api/peak", isPeakView, "peakNotRead");
  const config = useRead("/api/config", isConfigView, "configNotRead");
  const choice = useRead("/api/model-choice", isModelChoiceView, "modelChoiceNotRead");
  const runsPerRepo = useRead("/api/runs-per-repo", isRunsPerRepoView, "runsPerRepoNotRead");
  const runsAtOnce = useRead("/api/runs-at-once", isRunsAtOnceView, "runsAtOnceNotRead");
  const pollInterval = useRead("/api/poll-interval", isPollIntervalView, "pollIntervalNotRead");
  const projects = useProjectWindow(list, {
    reloadConfig: config.reload,
    reloadAutonomy: autonomy.reload,
  });
  const form = useConfigSave(
    {
      autoMerge: autonomy.status === "ready" ? autonomy.body.auto_merge.switch_on : null,
      avoidPeak: peak.status === "ready" ? avoidsPeak(peak.body.mode) : null,
      models: choice.status === "ready" ? choice.body : null,
      runsAtOnce: runsAtOnce.status === "ready" ? runsAtOnce.body : null,
      reviewWip: config.status === "ready" ? config.body.concurrency.review_wip : null,
      pollMinutes: pollInterval.status === "ready" ? pollInterval.body.poll_minutes : null,
    },
    autonomy.reload,
    config.reload,
  );
  const router = useRouter();
  const navigate = useNavigate();
  const canGoBack = useCanGoBack();
  const statusId = useId();

  function save() {
    void form.save();
  }

  function back() {
    if (canGoBack) {
      router.history.back();
    } else {
      void navigate({ to: "/" });
    }
  }

  return (
    <section aria-labelledby="config-title" className="px-padx pt-4 pb-band lg:pl-4">
      <div className="mx-auto max-w-[37.375rem]">
        <h1 id="config-title" className={pageTitleClass}>
          Configuration
        </h1>
        <SettingsCard
          autonomy={autonomy}
          projects={{ ...projects, status: list.state.status, stale: list.state.stale }}
          peak={peak}
          config={config}
          choice={choice}
          runsPerRepo={runsPerRepo}
          runsAtOnce={runsAtOnce}
          pollInterval={pollInterval}
          form={form}
        />
        <p
          id={statusId}
          role="status"
          className="mt-4 px-padx text-label leading-5 text-ink2 min-[600px]:px-0 min-[600px]:text-center"
        >
          {form.status}
        </p>
        {form.failure !== null && (
          <p
            role="alert"
            className="mt-1 px-padx text-label leading-5 text-stop min-[600px]:px-0 min-[600px]:text-center"
          >
            {form.failure}
          </p>
        )}
        <SavePair form={form} statusId={statusId} onBack={back} onSave={save} />
      </div>
      {projects.open !== null && (
        <ProjectWindow
          key={projects.open.repository}
          project={projects.open}
          mainOff={form.shown.autoMerge === false}
          onClose={projects.shut}
          onAnswered={projects.answered}
          onEnded={projects.ended}
        />
      )}
    </section>
  );
}
