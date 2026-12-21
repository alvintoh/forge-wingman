import type { ModelPhase } from "./model-choice";

/** The one open model list: which phase's it is, and the option the arrow keys are on, -1 for none. */
export type ListState = { phase: ModelPhase | null; active: number };

export const SHUT: ListState = { phase: null, active: 0 };

type Key = "open" | "close" | "next" | "prev" | "first" | "last" | "select";

// keyOf is what a key does to a combobox whose list is open or shut, as the select-only combobox
// pattern has it; null for a key it leaves alone.
function keyOf(key: string, open: boolean): Key | null {
  if (!open) {
    return ["ArrowDown", "ArrowUp", "Enter", " "].includes(key) ? "open" : null;
  }
  const keys: Record<string, Key> = {
    Escape: "close",
    Tab: "close",
    ArrowDown: "next",
    ArrowUp: "prev",
    Home: "first",
    End: "last",
    Enter: "select",
    " ": "select",
  };
  return keys[key] ?? null;
}

type Options = { options: readonly string[]; chosen: string };

// opened is the list of phase open on its chosen option, on none when none is chosen, and no list
// at all when there are no options to list.
function opened(phase: ModelPhase, { options, chosen }: Options): ListState {
  return options.length === 0 ? SHUT : { phase, active: options.indexOf(chosen) };
}

/** toggled is state after a press on phase's combobox: it opens that list and shuts any other. */
export function toggled(state: ListState, phase: ModelPhase, choices: Options): ListState {
  return state.phase === phase ? SHUT : opened(phase, choices);
}

/** The outcome of a key: the list's new state, the model it chose, and whether the key was used. */
type KeyResult = { state: ListState; choose: string | null; handled: boolean };

/** pressed is what a key does to phase's combobox, whose list is open when state is on it. */
export function pressed(
  state: ListState,
  phase: ModelPhase,
  key: string,
  choices: Options,
): KeyResult {
  const open = state.phase === phase;
  const action = keyOf(key, open);
  const last = choices.options.length - 1;
  const at = (active: number): KeyResult => ({
    state: { phase, active: Math.min(last, Math.max(0, active)) },
    choose: null,
    handled: true,
  });
  switch (action) {
    case null:
      return { state, choose: null, handled: false };
    case "open":
      return { state: opened(phase, choices), choose: null, handled: true };
    case "close":
      return { state: SHUT, choose: null, handled: key !== "Tab" };
    case "next":
      return at(state.active + 1);
    case "prev":
      return at(state.active - 1);
    case "first":
      return at(0);
    case "last":
      return at(last);
    case "select":
      if (state.active < 0) {
        return { state, choose: null, handled: true };
      }
      return { state: SHUT, choose: choices.options[state.active] ?? null, handled: true };
  }
}

/** pressedOutside is state after a press that landed in insidePhase's select, or in none: any other list shuts. */
export function pressedOutside(state: ListState, insidePhase: string | null): ListState {
  return state.phase === null || state.phase === insidePhase ? state : SHUT;
}

/** What choosing a model does outside the list's own state. */
type Choosing = {
  shut: () => void;
  onChoose: (phase: ModelPhase, model: string) => void;
  focus: (phase: ModelPhase) => void;
};

/** choose shuts the list, hands the model on, and puts focus back on the phase's combobox. */
export function choose(phase: ModelPhase, model: string, { shut, onChoose, focus }: Choosing) {
  shut();
  onChoose(phase, model);
  focus(phase);
}

/** optionId is the id of a phase's kth option, which the combobox names while that option is active. */
export const optionId = (phase: ModelPhase, k: number) => `config-model-${phase}-${k}`;
