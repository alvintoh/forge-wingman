import type { KeyboardEvent, MouseEvent } from "react";
import { modelName } from "../autonomy/format";
import type { ModelPhase } from "./model-choice";
import { optionId } from "./model-list";

type ModelSelectProps = {
  phase: ModelPhase;
  // The phase's model, null until the models are read.
  model: string | null;
  options: readonly string[];
  open: boolean;
  // The option the arrow keys are on while the list is open.
  active: number;
  disabled: boolean;
  // Whether the phase's model is no longer one the plan offers: nothing is ticked and it says so aloud.
  stale: boolean;
  onToggle: (phase: ModelPhase) => void;
  // Says whether the key was used, so the page does not also scroll or tab on it.
  onKey: (phase: ModelPhase, key: string) => boolean;
  onChoose: (phase: ModelPhase, model: string) => void;
};

function Tick() {
  return (
    <svg aria-hidden="true" width="8.5" height="6.5" viewBox="0 0 8.5 6.5" className="shrink-0">
      <path
        d="M0 3.5l3 3l5.5 -6.5"
        fill="none"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/**
 * ModelSelect is one phase's model as a select-only combobox: visibly 28px tall in a 44px target,
 * the model's full name and a chevron, ringed in the accent while its list is open. The list floats
 * under it, one 44px row per option with the chosen one ticked on a track row. Focus stays on the
 * combobox; the arrow keys move the active option, which aria-activedescendant names.
 */
export function ModelSelect({
  phase,
  model,
  options,
  open,
  active,
  disabled,
  stale,
  onToggle,
  onKey,
  onChoose,
}: ModelSelectProps) {
  const listId = `config-model-${phase}-list`;
  const staleId = `config-model-${phase}-stale`;

  function choose(event: MouseEvent<HTMLLIElement>) {
    onChoose(phase, event.currentTarget.dataset.model ?? "");
  }

  // A press must not take focus off the combobox, which holds it while the list is open.
  function keepFocus(event: MouseEvent<HTMLLIElement>) {
    event.preventDefault();
  }

  function onClick() {
    onToggle(phase);
  }

  function onKeyDown(event: KeyboardEvent<HTMLButtonElement>) {
    if (onKey(phase, event.key)) {
      event.preventDefault();
    }
  }

  return (
    <div data-model-select={phase} className="relative w-full">
      <button
        type="button"
        role="combobox"
        aria-label={`${phase.charAt(0).toUpperCase()}${phase.slice(1)} model`}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={listId}
        aria-activedescendant={open && active >= 0 ? optionId(phase, active) : undefined}
        aria-disabled={options.length === 0}
        aria-describedby={stale ? staleId : undefined}
        disabled={disabled}
        onClick={onClick}
        onKeyDown={onKeyDown}
        className={`relative flex h-7 w-full cursor-pointer items-center justify-between gap-2 rounded-control bg-ground pr-3.25 pl-2.5 text-left text-label font-semibold text-ink before:absolute before:inset-x-0 before:-inset-y-2 before:content-[''] disabled:cursor-not-allowed disabled:bg-track disabled:text-muted aria-disabled:cursor-not-allowed aria-disabled:text-muted ${open ? "ring-2 ring-accent" : "ring-1 ring-ink2 disabled:ring-track"} ring-inset`}
      >
        <span className="min-w-0 truncate">{model === null ? "" : modelName(model)}</span>
        <svg
          aria-hidden="true"
          width="9"
          height="5"
          viewBox="0 0 9 5"
          className="shrink-0 text-ink2"
        >
          <path
            d="M0 0.5l4.5 4.5l4.5 -4.5"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.75"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      </button>
      {stale && (
        <span id={staleId} className="sr-only">
          No longer offered
        </span>
      )}
      <ul
        id={listId}
        role="listbox"
        aria-label="Model"
        hidden={!open}
        className="absolute top-[calc(100%+4px)] right-0 left-0 z-20 max-h-68 overflow-y-auto rounded-control bg-card p-1 ring-1 ring-hair ring-inset shadow-[0_8px_28px_color-mix(in_srgb,var(--color-ink)_16%,transparent)]"
      >
        {options.map((option, k) => {
          const chosen = !stale && option === model;
          return (
            <li
              key={option}
              id={optionId(phase, k)}
              role="option"
              aria-selected={chosen}
              data-model={option}
              onMouseDown={keepFocus}
              onClick={choose}
              className={`flex h-11 cursor-pointer items-center gap-2.5 rounded-control px-3 text-label text-ink ${chosen ? "bg-track font-semibold" : "hover:bg-track/60"} ${open && k === active ? "outline-3 -outline-offset-3 outline-accent" : ""}`}
            >
              <span className="grid w-2 shrink-0 place-items-center">{chosen && <Tick />}</span>
              <span className="min-w-0 truncate">{modelName(option)}</span>
            </li>
          );
        })}
      </ul>
    </div>
  );
}
