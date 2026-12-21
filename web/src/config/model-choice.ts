import { isString, listOf, shape } from "../autonomy/guard";

/** The phases whose model the owner chooses, in the order they run. */
export const MODEL_PHASES = ["plan", "build", "review"] as const;

export type ModelPhase = (typeof MODEL_PHASES)[number];

/**
 * ModelChoiceView is the model-choice endpoint's answer: each phase's model, the models it may be
 * set to, and the phases whose stored model is no longer one of them.
 */
export type ModelChoiceView = {
  plan: string;
  build: string;
  review: string;
  options: string[];
  invalid: string[];
};

/** isModelChoiceView narrows the model-choice endpoint's answer. */
export const isModelChoiceView = shape<ModelChoiceView>({
  plan: isString,
  build: isString,
  review: isString,
  options: listOf(isString),
  invalid: listOf(isString),
});

/** Each phase's model, as the page shows it. */
export type ShownModels = Record<ModelPhase, string>;

/**
 * isStale says whether model, as shown for phase, is no longer one the plan offers: not a listed
 * option, or the saved model of a phase the endpoint names invalid.
 */
function isStale(view: ModelChoiceView, phase: ModelPhase, model: string): boolean {
  return !view.options.includes(model) || (view.invalid.includes(phase) && model === view[phase]);
}

/** shownModels is each phase's model in view. */
export function shownModels(view: ModelChoiceView): ShownModels {
  return { plan: view.plan, build: view.build, review: view.review };
}

/**
 * listChoices is what phase's list offers: the models read, and the one it shows as chosen, none
 * while that model is stale or the models are not read.
 */
export function listChoices(
  view: ModelChoiceView | null,
  models: ShownModels | null,
  phase: ModelPhase,
): { options: readonly string[]; chosen: string } {
  const chosen = isShownStale(view, models, phase) ? "" : (models?.[phase] ?? "");
  return { options: view?.options ?? [], chosen };
}

/** isShownStale says whether phase shows a model the read models no longer offer. */
export function isShownStale(
  view: ModelChoiceView | null,
  models: ShownModels | null,
  phase: ModelPhase,
): boolean {
  const model = models?.[phase];
  return view !== null && model !== undefined && isStale(view, phase, model);
}
