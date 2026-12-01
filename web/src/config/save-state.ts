import { useState } from "react";
import { isBoolean, shape } from "../autonomy/guard";
import { postJSON } from "../post-json";
import { inReviewWipRange, isReviewWIPView, parsedReviewWip } from "./review-wip";
import { isRunsAtOnceView } from "./runs-at-once";
import type { RunsAtOnceView } from "./runs-at-once";
import { PEAK_MODE, avoidsPeak, isPeakView, isPollIntervalView } from "./types";
import type { PeakView } from "./types";

/**
 * The page's two switches, the runs-at-once N, the Review WIP and the poll interval; a staged
 * value is one the owner set and has not saved. A staged Review WIP may sit outside its bounds
 * while the owner corrects it.
 */
type Staged = {
  autoMerge?: boolean;
  avoidPeak?: boolean;
  runsAtOnce?: number;
  // The Review WIP as the owner typed it, which may be empty or not a whole number until corrected.
  reviewWip?: string;
  pollMinutes?: number;
};

type Switch = "autoMerge" | "avoidPeak";
type Setting = keyof Staged;

// Each setting's name in the words that report a save, in page order, which is the order it saves.
const SETTING_NAMES: Record<Setting, string> = {
  autoMerge: "Auto-merge",
  avoidPeak: "Avoid peak hours",
  runsAtOnce: "Runs at once",
  reviewWip: "Review WIP",
  pollMinutes: "Poll every",
};
const SAVE_ORDER: readonly Setting[] = [
  "autoMerge",
  "avoidPeak",
  "runsAtOnce",
  "reviewWip",
  "pollMinutes",
];

/** Each setting's saved value, null until it is read. */
type Saved = {
  autoMerge: boolean | null;
  avoidPeak: boolean | null;
  runsAtOnce: RunsAtOnceView | null;
  reviewWip: number | null;
  pollMinutes: number | null;
};

type Answers = {
  // The switch the auto-merge endpoint answered last, shown until the state reloads.
  autoMerge: boolean | null;
  peak: PeakView | null;
  runsAtOnce: RunsAtOnceView | null;
  reviewWip: number | null;
  pollMinutes: number | null;
};

/** The values the last save set, each until the next change. */
type LastSaved = { runsAtOnce?: number; reviewWip?: number; pollMinutes?: number };

type Status = {
  saving: boolean;
  changed: boolean;
  lastSaved: LastSaved;
};

/** What each control shows: the staged value, else the saved one. */
type Shown = {
  autoMerge: boolean | null;
  avoidPeak: boolean | null;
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
  setRunsAtOnce: (n: number) => void;
  setReviewWip: (text: string) => void;
  setPollMinutes: (minutes: number) => void;
  save: () => Promise<void>;
};

// savedWords names each value the last save set, in page order.
function savedWords({ runsAtOnce, reviewWip, pollMinutes }: LastSaved): string[] {
  return [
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
  return SAVE_ORDER.some((setting) => staged[setting] !== undefined);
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

// post sends body to path and returns the answer once guard has checked it.
async function post<T>(
  path: string,
  body: Record<string, string | number | boolean>,
  guard: (answer: unknown) => answer is T,
): Promise<T> {
  const response = await postJSON(path, body);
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
  answers: { autoMerge: null, peak: null, runsAtOnce: null, reviewWip: null, pollMinutes: null },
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

/**
 * afterSave is form once answer has arrived: the answer adopted as the saved value, the setting no
 * longer staged, and a value the status line reports remembered.
 */
export function afterSave(form: Form, answer: SavedAnswer): Form {
  const staged = unstage(form.staged, answer.setting);
  const { answers, lastSaved } = form;
  switch (answer.setting) {
    case "autoMerge":
      return { ...form, staged, answers: { ...answers, autoMerge: answer.enabled } };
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

/** currentOf is each setting's saved value: a save's answer, else what the page read. */
export function currentOf(saved: Saved, answers: Answers): Saved {
  return {
    autoMerge: answers.autoMerge ?? saved.autoMerge,
    avoidPeak: answers.peak === null ? saved.avoidPeak : avoidsPeak(answers.peak.mode),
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
  // A Review WIP its endpoint would refuse is no change yet: the status says so until corrected.
  const changed = isChanged(isSavable(staged) ? staged : unstage(staged, "reviewWip"));
  const valid = isSavable(staged);
  return {
    shown: {
      autoMerge: staged.autoMerge ?? current.autoMerge,
      avoidPeak: staged.avoidPeak ?? current.avoidPeak,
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

// failureWords names what did not save and, where something did, what did.
function failureWords(failed: Setting[], saved: Setting[]): string {
  const names = (settings: Setting[]) => settings.map((s) => SETTING_NAMES[s]).join(" and ");
  const lost = `${names(failed)} could not be saved.`;
  return saved.length === 0 ? lost : `${lost} ${names(saved)} was saved.`;
}

/**
 * saveStaged posts each staged setting to its endpoint, one after the other in page order, and
 * hands each answer to onSaved as it arrives. A failure is logged and the rest still save; it
 * answers which settings failed and which saved.
 */
export async function saveStaged(
  staged: Staged,
  onSaved: (answer: SavedAnswer) => void,
): Promise<{ failed: Setting[]; done: Setting[] }> {
  const failed: Setting[] = [];
  const done: Setting[] = [];
  for (const setting of SAVE_ORDER) {
    if (staged[setting] === undefined) {
      continue;
    }
    try {
      if (setting === "autoMerge") {
        const body = { enabled: staged.autoMerge === true };
        const { enabled } = await post("/api/auto-merge", body, isEnabled);
        onSaved({ setting, enabled });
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
      done.push(setting);
    } catch (err: unknown) {
      console.error("configNotSaved", setting, err);
      failed.push(setting);
    }
  }
  return { failed, done };
}

/**
 * useConfigSave holds the switches, the runs-at-once N, the Review WIP and the poll interval the
 * owner staged and saves only what differs from the saved value, one endpoint after the other in
 * page order. A success adopts the endpoint's answer and clears that value; a failure keeps it
 * staged and the words name it. onAutoMergeSaved re-reads the auto-merge state.
 */
export function useConfigSave(saved: Saved, onAutoMergeSaved: () => void): ConfigForm {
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
    stage(setting, !(form.staged[setting] ?? current[setting]), current[setting]);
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
    if (answer.setting === "autoMerge") {
      onAutoMergeSaved();
    }
  }

  async function save() {
    await saveWhenAllowed({ changed: view.changed, valid: view.valid, saving }, async () => {
      setSaving(true);
      setFailure(null);
      const { failed, done } = await saveStaged(form.staged, onSaved);
      setSaving(false);
      setFailure(failed.length === 0 ? null : failureWords(failed, done));
    });
  }

  return {
    ...view,
    saving,
    failure,
    toggle,
    setRunsAtOnce,
    setReviewWip,
    setPollMinutes,
    save,
  };
}
