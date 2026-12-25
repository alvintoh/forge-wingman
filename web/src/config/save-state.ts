import { useState } from "react";
import { isBoolean, shape } from "../autonomy/guard";
import { modelName } from "../autonomy/format";
import { postJSON } from "../post-json";
import { isModelChoiceView, shownModels } from "./model-choice";
import type { ModelChoiceView, ModelPhase, ShownModels } from "./model-choice";
import {
  isProjectSetting,
  isSavedSwitches,
  projectSetting,
  settingName,
  settingParts,
  settingsOf,
} from "./project-switches";
import type { ProjectSetting, ProjectSwitches, SavedSwitches } from "./project-switches";
import { inReviewWipRange, isReviewWIPView, parsedReviewWip } from "./review-wip";
import { isRunsAtOnceView } from "./runs-at-once";
import type { RunsAtOnceView } from "./runs-at-once";
import { PEAK_MODE, avoidsPeak, isPeakView, isPollIntervalView } from "./types";
import type { PeakView } from "./types";

/**
 * The page's two switches, each project's two, each phase's model, the runs-at-once N, the Review
 * WIP and the poll interval; a staged value is one the owner set and has not saved. A staged Review
 * WIP may sit outside its bounds while the owner corrects it.
 */
type Staged = {
  autoMerge?: boolean;
  avoidPeak?: boolean;
  planModel?: string;
  buildModel?: string;
  reviewModel?: string;
  runsAtOnce?: number;
  // The Review WIP as the owner typed it, which may be empty or not a whole number until corrected.
  reviewWip?: string;
  pollMinutes?: number;
  [setting: ProjectSetting]: boolean | undefined;
};

type Switch = "autoMerge" | "avoidPeak" | ProjectSetting;
type Setting = keyof Staged;
type PageSetting = Exclude<Setting, ProjectSetting>;
type ModelSetting = "planModel" | "buildModel" | "reviewModel";

const MODEL_SETTING: Record<ModelPhase, ModelSetting> = {
  plan: "planModel",
  build: "buildModel",
  review: "reviewModel",
};
const PHASE_OF: Record<ModelSetting, ModelPhase> = {
  planModel: "plan",
  buildModel: "build",
  reviewModel: "review",
};

function isModelSetting(setting: Setting): setting is ModelSetting {
  return setting in PHASE_OF;
}

// Each of the page's own settings' names in the words that report a save.
const SETTING_NAMES: Record<PageSetting, string> = {
  autoMerge: "Auto-merge",
  planModel: "Plan model",
  buildModel: "Build model",
  reviewModel: "Review model",
  avoidPeak: "Avoid peak hours",
  runsAtOnce: "Runs at once",
  reviewWip: "Review WIP",
  pollMinutes: "Poll every",
};
// The page's own settings under the Projects section, in page order.
const AFTER_PROJECTS: readonly PageSetting[] = [
  "planModel",
  "buildModel",
  "reviewModel",
  "avoidPeak",
  "runsAtOnce",
  "reviewWip",
  "pollMinutes",
];

// saveOrder is staged's settings in page order, which is the order they save: the projects' own go
// in the order of projects.
function saveOrder(staged: Staged, projects: readonly ProjectSwitches[]): Setting[] {
  const drawn = settingsOf(projects);
  const ofProjects = Object.keys(staged)
    .filter(isProjectSetting)
    .toSorted((a, b) => drawn.indexOf(a) - drawn.indexOf(b));
  const order: Setting[] = ["autoMerge", ...ofProjects, ...AFTER_PROJECTS];
  return order.filter((setting) => staged[setting] !== undefined);
}

/** Each setting's saved value, null until it is read. */
type Saved = {
  autoMerge: boolean | null;
  projects: ProjectSwitches[] | null;
  avoidPeak: boolean | null;
  models: ModelChoiceView | null;
  runsAtOnce: RunsAtOnceView | null;
  reviewWip: number | null;
  pollMinutes: number | null;
};

type Answers = {
  // The switch the auto-merge endpoint answered last, shown until the state reloads.
  autoMerge: boolean | null;
  // What the project settings endpoint answered last for each repository.
  projects: Record<string, SavedSwitches>;
  peak: PeakView | null;
  models: ModelChoiceView | null;
  runsAtOnce: RunsAtOnceView | null;
  reviewWip: number | null;
  pollMinutes: number | null;
};

/** The values the last save set, each until the next change. */
type LastSaved = {
  planModel?: string;
  buildModel?: string;
  reviewModel?: string;
  runsAtOnce?: number;
  reviewWip?: number;
  pollMinutes?: number;
};

type Status = {
  saving: boolean;
  changed: boolean;
  lastSaved: LastSaved;
};

/** What each control shows: the staged value, else the saved one. */
type Shown = {
  autoMerge: boolean | null;
  projects: ProjectSwitches[] | null;
  avoidPeak: boolean | null;
  // Each phase's model, null until the models are read.
  models: ShownModels | null;
  runsAtOnce: number | null;
  reviewWip: string | null;
  pollMinutes: number | null;
};

/**
 * What the page shows of its settings: each control's value, whether anything changed or is
 * refused, and the status line.
 */
type FormView = {
  shown: Shown;
  saved: Saved;
  changed: boolean;
  valid: boolean;
  status: string;
};

/** The page's settings form: what it shows and holds, and how a change is staged and saved. */
export type ConfigForm = FormView & {
  saving: boolean;
  failure: string | null;
  toggle: (setting: Switch) => void;
  setModel: (phase: ModelPhase, model: string) => void;
  setRunsAtOnce: (n: number) => void;
  setReviewWip: (text: string) => void;
  setPollMinutes: (minutes: number) => void;
  save: () => Promise<void>;
};

// savedWords names each value the last save set, in page order.
function savedWords({
  planModel,
  buildModel,
  reviewModel,
  runsAtOnce,
  reviewWip,
  pollMinutes,
}: LastSaved): string[] {
  return [
    planModel === undefined ? null : `Plan model is now ${modelName(planModel)}`,
    buildModel === undefined ? null : `Build model is now ${modelName(buildModel)}`,
    reviewModel === undefined ? null : `Review model is now ${modelName(reviewModel)}`,
    runsAtOnce === undefined ? null : `Runs at once is now ${runsAtOnce}`,
    reviewWip === undefined ? null : `Review WIP is now ${reviewWip}`,
    pollMinutes === undefined ? null : `Poll every is now ${pollMinutes} minutes`,
  ].filter((words) => words !== null);
}

/** statusWords is the line under the page's settings: what a SAVE would do, or has just done. */
export function statusWords({ saving, changed, lastSaved }: Status): string {
  if (saving) {
    return "Saving…";
  }
  if (changed) {
    return "Change not saved yet.";
  }
  const saved = savedWords(lastSaved);
  if (saved.length > 0) {
    return `Saved. ${saved.join(" and ")}.`;
  }
  return "No changes to save.";
}

/** restage is was with setting staged at value; setting it back to the saved value is no change. */
export function restage<K extends Setting>(
  was: Staged,
  setting: K,
  value: Staged[K],
  savedValue: Staged[K] | null,
): Staged {
  const next = { ...was };
  if (value === savedValue) {
    delete next[setting];
  } else {
    next[setting] = value;
  }
  return next;
}

/** isChanged says whether anything is staged for a SAVE. */
export function isChanged(staged: Staged): boolean {
  return Object.values(staged).some((value) => value !== undefined);
}

/**
 * isSavable says whether every staged value is one its endpoint accepts; a Review WIP empty or
 * not a whole number in range is not, so SAVE stays inactive until it is corrected.
 */
export function isSavable(staged: Staged): boolean {
  return staged.reviewWip === undefined || inReviewWipRange(staged.reviewWip);
}

/**
 * SaveGates are what decides whether the page may save: something changed, every staged value is
 * one its endpoint accepts, and no save is already running.
 */
type SaveGates = { changed: boolean; valid: boolean; saving: boolean };

/** canSave says whether a SAVE may run; the page's SAVE is inactive exactly when this is false. */
export function canSave({ changed, valid, saving }: SaveGates): boolean {
  return changed && valid && !saving;
}

/**
 * saveWhenAllowed runs save only when the form may be saved, so a click on an inactive SAVE does
 * nothing; it answers whether it ran.
 */
export async function saveWhenAllowed(
  form: SaveGates,
  save: () => Promise<void>,
): Promise<boolean> {
  if (!canSave(form)) {
    return false;
  }
  await save();
  return true;
}

const isEnabled = shape<{ enabled: boolean }>({ enabled: isBoolean });

/** Refusal is an endpoint's 400, which carries the reason it refused. */
class Refusal extends Error {}

// post sends body to path and returns the answer once guard has checked it; with refusals set, a
// 400 throws a Refusal holding the endpoint's reason.
async function post<T>(
  path: string,
  body: Record<string, unknown>,
  guard: (answer: unknown) => answer is T,
  refusals = false,
): Promise<T> {
  const response = await postJSON(path, body);
  if (refusals && response.status === 400) {
    throw new Refusal((await response.text()).trim());
  }
  if (!response.ok) {
    throw new Error(`${path} answered ${response.status}`);
  }
  const answer: unknown = await response.json();
  if (!guard(answer)) {
    throw new Error(`${path} answered a document of another shape`);
  }
  return answer;
}

/** One endpoint's answer to a save, named by the setting it saved. */
export type SavedAnswer =
  | { setting: "autoMerge"; enabled: boolean }
  | { setting: ProjectSetting; switches: SavedSwitches }
  | { setting: "models"; choice: ModelChoiceView; changed: ModelSetting[] }
  | { setting: "avoidPeak"; view: PeakView }
  | { setting: "runsAtOnce"; view: RunsAtOnceView }
  | { setting: "reviewWip"; reviewWip: number }
  | { setting: "pollMinutes"; minutes: number };

/** What the page holds of its settings between reads: what is staged, and what saves answered. */
export type Form = {
  staged: Staged;
  answers: Answers;
  lastSaved: LastSaved;
};

/** EMPTY_FORM is the page before any change or save. */
export const EMPTY_FORM: Form = {
  staged: {},
  answers: {
    autoMerge: null,
    projects: {},
    peak: null,
    models: null,
    runsAtOnce: null,
    reviewWip: null,
    pollMinutes: null,
  },
  lastSaved: {},
};

/**
 * withStaged is form with setting staged at value, or no longer staged once value is the saved one;
 * a change drops what the last save reported.
 */
export function withStaged<K extends Setting>(
  form: Form,
  setting: K,
  value: Staged[K],
  savedValue: Staged[K] | null,
): Form {
  return { ...form, staged: restage(form.staged, setting, value, savedValue), lastSaved: {} };
}

// unstage is staged without setting.
function unstage(staged: Staged, setting: Setting): Staged {
  const next = { ...staged };
  delete next[setting];
  return next;
}

/** withoutStaged is form with each of settings no longer staged, as when its save was refused. */
export function withoutStaged(form: Form, settings: Setting[]): Form {
  return { ...form, staged: settings.reduce(unstage, form.staged) };
}

/**
 * afterSave is form once answer has arrived: the answer adopted as the saved value, the setting no
 * longer staged, and a value the status line reports remembered.
 */
export function afterSave(form: Form, answer: SavedAnswer): Form {
  const staged =
    answer.setting === "models"
      ? answer.changed.reduce(unstage, form.staged)
      : unstage(form.staged, answer.setting);
  const { answers, lastSaved } = form;
  if ("switches" in answer) {
    const { repository } = settingParts(answer.setting);
    // A null auto_merge says the choices could not be read, so the last one answered still stands.
    const auto_merge =
      answer.switches.auto_merge ?? answers.projects[repository]?.auto_merge ?? null;
    const projects = {
      ...answers.projects,
      [repository]: { ...answer.switches, auto_merge },
    };
    return { ...form, staged, answers: { ...answers, projects } };
  }
  switch (answer.setting) {
    case "autoMerge":
      return { ...form, staged, answers: { ...answers, autoMerge: answer.enabled } };
    case "models":
      return {
        staged,
        answers: { ...answers, models: answer.choice },
        lastSaved: {
          ...lastSaved,
          ...Object.fromEntries(
            answer.changed.map((setting) => [setting, answer.choice[PHASE_OF[setting]]]),
          ),
        },
      };
    case "avoidPeak":
      return { ...form, staged, answers: { ...answers, peak: answer.view } };
    case "runsAtOnce":
      return {
        staged,
        answers: { ...answers, runsAtOnce: answer.view },
        lastSaved: { ...lastSaved, runsAtOnce: answer.view.runs_at_once },
      };
    case "reviewWip":
      return {
        staged,
        answers: { ...answers, reviewWip: answer.reviewWip },
        lastSaved: { ...lastSaved, reviewWip: answer.reviewWip },
      };
    case "pollMinutes":
      return {
        staged,
        answers: { ...answers, pollMinutes: answer.minutes },
        lastSaved: { ...lastSaved, pollMinutes: answer.minutes },
      };
  }
}

/**
 * changesMergeState says whether a save changed what the auto-merge state is read from: the main
 * switch, or a project's own auto-merge.
 */
export function changesMergeState({ setting }: SavedAnswer): boolean {
  return (
    setting === "autoMerge" ||
    (isProjectSetting(setting) && settingParts(setting).field === "auto_merge")
  );
}

/** currentOf is each setting's saved value: a save's answer, else what the page read. */
export function currentOf(saved: Saved, answers: Answers): Saved {
  return {
    autoMerge: answers.autoMerge ?? saved.autoMerge,
    projects:
      saved.projects?.map((project) => {
        const answer = answers.projects[project.repository];
        return answer === undefined
          ? project
          : {
              ...project,
              auto_merge: answer.auto_merge ?? project.auto_merge,
              clear_blockers: answer.clear_blockers,
            };
      }) ?? null,
    avoidPeak: answers.peak === null ? saved.avoidPeak : avoidsPeak(answers.peak.mode),
    models: answers.models ?? saved.models,
    runsAtOnce: answers.runsAtOnce ?? saved.runsAtOnce,
    reviewWip: answers.reviewWip ?? saved.reviewWip,
    pollMinutes: answers.pollMinutes ?? saved.pollMinutes,
  };
}

/**
 * formView is what the page shows of form: each control's value (the staged one, else the saved
 * one), whether anything savable is staged, whether every staged value is savable, and the status
 * line.
 */
export function formView(saved: Saved, form: Form, saving: boolean): FormView {
  const current = currentOf(saved, form.answers);
  const { staged } = form;
  const models = current.models === null ? null : shownModels(current.models);
  // A Review WIP its endpoint would refuse is no change yet: the status says so until corrected.
  const changed = isChanged(isSavable(staged) ? staged : unstage(staged, "reviewWip"));
  const valid = isSavable(staged);
  return {
    shown: {
      autoMerge: staged.autoMerge ?? current.autoMerge,
      projects:
        current.projects?.map((project) => ({
          ...project,
          auto_merge:
            staged[projectSetting("auto_merge", project.repository)] ?? project.auto_merge,
          clear_blockers:
            staged[projectSetting("clear_blockers", project.repository)] ?? project.clear_blockers,
        })) ?? null,
      avoidPeak: staged.avoidPeak ?? current.avoidPeak,
      models:
        models === null
          ? null
          : {
              plan: staged.planModel ?? models.plan,
              build: staged.buildModel ?? models.build,
              review: staged.reviewModel ?? models.review,
            },
      runsAtOnce: staged.runsAtOnce ?? current.runsAtOnce?.runs_at_once ?? null,
      reviewWip:
        staged.reviewWip ?? (current.reviewWip === null ? null : String(current.reviewWip)),
      pollMinutes: staged.pollMinutes ?? current.pollMinutes,
    },
    saved: current,
    changed,
    valid,
    status: statusWords({ saving, changed, lastSaved: form.lastSaved }),
  };
}

/** failureWords names what did not save, the reason a refusal gave and, where something did, what did. */
export function failureWords(
  failed: Setting[],
  saved: Setting[],
  refused: Refused,
  projects: readonly ProjectSwitches[] = [],
): string {
  const nameOf = (setting: Setting) =>
    isProjectSetting(setting) ? settingName(setting, projects) : SETTING_NAMES[setting];
  const names = (settings: Setting[]) => settings.map(nameOf).join(" and ");
  // The models save together, so a refusal names one reason for all of them.
  const reasons = new Set(failed.map((s) => refused[s]).filter((reason) => reason !== undefined));
  const lost = [`${names(failed)} could not be saved.`, ...reasons].join(" ");
  return saved.length === 0 ? lost : `${lost} ${names(saved)} was saved.`;
}

/** The reason each setting's endpoint gave for refusing it. */
type Refused = Partial<Record<Setting, string>>;

/**
 * saveStaged posts each staged setting to its endpoint, one after the other in page order, where
 * projects gives the order of the projects' own, and hands each answer to onSaved as it arrives. A
 * failure is logged and the rest still save; it answers which settings failed, the reason a model's
 * endpoint refused it with, and which saved.
 */
export async function saveStaged(
  staged: Staged,
  onSaved: (answer: SavedAnswer) => void,
  projects: readonly ProjectSwitches[] = [],
): Promise<{ failed: Setting[]; done: Setting[]; refused: Refused }> {
  const failed: Setting[] = [];
  const done: Setting[] = [];
  const refused: Refused = {};
  async function saveSetting(setting: Setting) {
    if (setting === "autoMerge") {
      const body = { enabled: staged.autoMerge === true };
      const { enabled } = await post("/api/auto-merge", body, isEnabled);
      onSaved({ setting, enabled });
    } else if (isProjectSetting(setting)) {
      const { field, repository } = settingParts(setting);
      const body = { repository, [field]: staged[setting] === true };
      const switches = await post("/api/projects/settings", body, isSavedSwitches);
      onSaved({ setting, switches });
    } else if (setting === "avoidPeak") {
      const mode = staged.avoidPeak === true ? PEAK_MODE.offPeakOnly : PEAK_MODE.always;
      onSaved({ setting, view: await post("/api/peak", { mode }, isPeakView) });
    } else if (setting === "runsAtOnce" && staged.runsAtOnce !== undefined) {
      const body = { runs_at_once: staged.runsAtOnce };
      onSaved({ setting, view: await post("/api/runs-at-once", body, isRunsAtOnceView) });
    } else if (setting === "reviewWip" && staged.reviewWip !== undefined) {
      const reviewWip = parsedReviewWip(staged.reviewWip);
      if (reviewWip === null) {
        throw new Error(`${staged.reviewWip} is not a whole number`);
      }
      const body = { review_wip: reviewWip };
      const view = await post("/api/review-wip", body, isReviewWIPView);
      onSaved({ setting, reviewWip: view.review_wip });
    } else if (setting === "pollMinutes" && staged.pollMinutes !== undefined) {
      const body = { poll_minutes: staged.pollMinutes };
      const view = await post("/api/poll-interval", body, isPollIntervalView);
      onSaved({ setting, minutes: view.poll_minutes });
    }
  }

  // saveModels posts every staged model in one request, which the endpoint saves whole or not at all.
  async function saveModels(changed: ModelSetting[]) {
    const models: Partial<Record<ModelPhase, string>> = {};
    for (const setting of changed) {
      models[PHASE_OF[setting]] = staged[setting];
    }
    const choice = await post("/api/model-choice", { models }, isModelChoiceView, true);
    onSaved({ setting: "models", choice, changed });
  }

  // attempt saves settings that save together, recording how it went.
  async function attempt(settings: Setting[], save: () => Promise<void>) {
    try {
      await save();
      done.push(...settings);
    } catch (err: unknown) {
      failed.push(...settings);
      for (const setting of settings) {
        console.error("configNotSaved", setting, err);
        if (err instanceof Refusal) {
          refused[setting] = err.message;
        }
      }
    }
  }

  const order = saveOrder(staged, projects);
  const models = order.filter(isModelSetting);
  for (const setting of order) {
    if (!isModelSetting(setting)) {
      await attempt([setting], () => saveSetting(setting));
    } else if (setting === models[0]) {
      await attempt(models, () => saveModels(models));
    }
  }
  return { failed, done, refused };
}

/**
 * saveForm saves staged through saveStaged, hands each answer to onSaved, drops a refused setting
 * from the staged values by applying the change to the form, and answers the words for a failure,
 * null when everything saved. onDone runs once the saves have all ended, whether or not they
 * succeeded, for what a save changes outside the form.
 */
export async function saveForm(
  staged: Staged,
  onSaved: (answer: SavedAnswer) => void,
  apply: (change: (was: Form) => Form) => void,
  onDone: () => void,
  projects: readonly ProjectSwitches[] = [],
): Promise<string | null> {
  const { failed, done, refused } = await saveStaged(staged, onSaved, projects);
  onDone();
  // A refused model is no longer staged, so the phase shows the model it had.
  apply((was) =>
    withoutStaged(
      was,
      failed.filter((setting) => refused[setting] !== undefined),
    ),
  );
  return failed.length === 0 ? null : failureWords(failed, done, refused, projects);
}

// switchOf is the value a switch has in values, null while it is unread.
function switchOf(values: Saved | Shown, setting: Switch): boolean | null {
  if (!isProjectSetting(setting)) {
    return values[setting];
  }
  const { field, repository } = settingParts(setting);
  return values.projects?.find((project) => project.repository === repository)?.[field] ?? null;
}

/** withToggled is form with the opposite of what a switch shows staged, or dropped when saved. */
export function withToggled(form: Form, saved: Saved, setting: Switch): Form {
  const view = formView(saved, form, false);
  return withStaged(form, setting, !switchOf(view.shown, setting), switchOf(view.saved, setting));
}

/**
 * useConfigSave holds the switches, the runs-at-once N, the Review WIP and the poll interval the
 * owner staged and saves only what differs from the saved value, one endpoint after the other in
 * page order. A success adopts the endpoint's answer and clears that value; a failure keeps it
 * staged and the words name it. onAutoMergeSaved re-reads the auto-merge state, after a save of
 * the main switch or of a project's own. onSaveDone runs after every save, refused or not, and
 * re-reads the configuration, whose markers a save clears.
 */
export function useConfigSave(
  saved: Saved,
  onAutoMergeSaved: () => void,
  onSaveDone: () => void,
): ConfigForm {
  const [form, setForm] = useState<Form>(EMPTY_FORM);
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);
  const view = formView(saved, form, saving);
  const current = view.saved;

  // stage sets a value and saves nothing.
  function stage<K extends Setting>(setting: K, value: Staged[K], savedValue: Staged[K] | null) {
    setFailure(null);
    setForm((was) => withStaged(was, setting, value, savedValue));
  }

  // toggle stages the opposite of what a switch shows.
  function toggle(setting: Switch) {
    setFailure(null);
    setForm((was) => withToggled(was, saved, setting));
  }

  // setModel stages a phase's model; it saves nothing.
  function setModel(phase: ModelPhase, model: string) {
    const savedModel = current.models === null ? null : shownModels(current.models)[phase];
    stage(MODEL_SETTING[phase], model, savedModel);
  }

  // setRunsAtOnce stages N; it saves nothing.
  function setRunsAtOnce(n: number) {
    stage("runsAtOnce", n, current.runsAtOnce?.runs_at_once ?? null);
  }

  // setReviewWip stages the text the owner typed, which may be empty or not a whole number until
  // corrected; a whole number the endpoint accepts is what SAVE posts.
  function setReviewWip(text: string) {
    const savedText = current.reviewWip === null ? null : String(current.reviewWip);
    stage("reviewWip", text, savedText);
  }

  // setPollMinutes stages the poll interval; it saves nothing.
  function setPollMinutes(minutes: number) {
    stage("pollMinutes", minutes, current.pollMinutes);
  }

  function onSaved(answer: SavedAnswer) {
    setForm((was) => afterSave(was, answer));
    if (changesMergeState(answer)) {
      onAutoMergeSaved();
    }
  }

  async function save() {
    await saveWhenAllowed({ changed: view.changed, valid: view.valid, saving }, async () => {
      setSaving(true);
      setFailure(null);
      const failure = await saveForm(
        form.staged,
        onSaved,
        setForm,
        onSaveDone,
        current.projects ?? [],
      );
      setSaving(false);
      setFailure(failure);
    });
  }

  return {
    ...view,
    saving,
    failure,
    toggle,
    setModel,
    setRunsAtOnce,
    setReviewWip,
    setPollMinutes,
    save,
  };
}
