import type { ChangeEvent, KeyboardEvent } from "react";

type StepHalfProps = {
  sign: "+" | "−";
  name: string;
  live: boolean;
  disabled: boolean;
  onStep: () => void;
};

// Each half's 44x44 hit area, undrawn: it starts at the half's left edge, so it never covers the
// typed value, and runs outward from the seam, up for "+" and down for "−", so the two never overlap.
const HIT_AREA = "before:absolute before:left-0 before:size-11 before:content-['']";
const HIT_FROM_SEAM = { "+": "before:bottom-0", "−": "before:top-0" } as const;

/**
 * StepHalf is one half of the stepper: visibly 24x13, in a 44x44 hit area that extends past the
 * unit's top ("+") or bottom ("−") and its right edge, and meets the other half's at the seam.
 */
function StepHalf({ sign, name, live, disabled, onStep }: StepHalfProps) {
  const top = sign === "+";
  return (
    <button
      type="button"
      tabIndex={-1}
      aria-label={name}
      disabled={!live || disabled}
      onClick={onStep}
      className={`relative flex h-6 w-full cursor-pointer disabled:cursor-not-allowed ${HIT_AREA} ${HIT_FROM_SEAM[sign]} ${top ? "items-end" : "items-start"}`}
    >
      <span
        aria-hidden="true"
        className={`mr-px flex h-3 flex-1 items-center justify-center ${top ? "rounded-tr-control" : "rounded-br-control border-t"} ${disabled ? "border-track" : "border-hair"} ${live || disabled ? "" : "bg-track"}`}
      >
        <svg viewBox="0 0 7 7" className="size-1.75" fill="none">
          <path
            d={top ? "M0 3.5h7M3.5 0v7" : "M0 3.5h7"}
            strokeWidth="1.5"
            strokeLinecap="round"
            className={live && !disabled ? "stroke-ink" : "stroke-muted"}
          />
        </svg>
      </span>
    </button>
  );
}

type StepperProps = {
  // The whole number the text names, null until it is one.
  value: number | null;
  // What a typed field shows, which may be empty or not a whole number.
  text?: string;
  // The bounds a step stops at.
  min: number;
  max: number;
  // The ids naming the control and describing it.
  labelledBy: string;
  describedBy: string;
  // The name each half is announced by.
  moreName: string;
  fewerName: string;
  disabled: boolean;
  onChange: (n: number) => void;
  // onType makes the value a field the owner may type into; it reports the text as typed.
  onType?: (text: string) => void;
};

/**
 * Stepper is a number's control, visibly 56x26 like the switch's track: the value as a
 * spinbutton, with "+" stacked over "−" at its right. Arrow Up and Down on the value step it too.
 * With onType the value is a field the owner may type into, which reports the text as typed so
 * the page can correct a value that is not a whole number.
 */
export function Stepper({
  value,
  text = "",
  min,
  max,
  labelledBy,
  describedBy,
  moreName,
  fewerName,
  disabled,
  onChange,
  onType,
}: StepperProps) {
  const canAdd = value !== null && value < max;
  const canTake = value !== null && value > min;

  // step moves the value by delta, landing inside the bounds when a typed value sits outside them.
  function step(delta: number) {
    if (value !== null && !disabled) {
      onChange(Math.min(max, Math.max(min, value + delta)));
    }
  }

  function add() {
    if (canAdd) {
      step(1);
    }
  }

  function take() {
    if (canTake) {
      step(-1);
    }
  }

  function onKeyDown(event: KeyboardEvent<HTMLElement>) {
    if (event.key === "ArrowUp") {
      event.preventDefault();
      add();
    } else if (event.key === "ArrowDown") {
      event.preventDefault();
      take();
    }
  }

  function onTypeText(event: ChangeEvent<HTMLInputElement>) {
    onType?.(event.target.value);
  }

  const valueClass = `flex items-center justify-center rounded-l-control border-r text-head font-semibold focus-visible:outline-3 focus-visible:outline-offset-2 focus-visible:outline-accent ${disabled ? "border-track text-muted" : "border-ink2 text-ink"}`;

  return (
    <div
      className={`flex h-6.5 w-14 shrink-0 rounded-control border ${disabled ? "border-track bg-track" : "border-ink2 bg-card"}`}
    >
      {onType === undefined ? (
        <div
          role="spinbutton"
          tabIndex={0}
          aria-labelledby={labelledBy}
          aria-describedby={describedBy}
          aria-valuemin={min}
          aria-valuemax={max}
          aria-valuenow={value ?? undefined}
          aria-disabled={disabled}
          onKeyDown={onKeyDown}
          className={`${valueClass} w-7.75`}
        >
          {value}
        </div>
      ) : (
        <input
          type="text"
          inputMode="numeric"
          role="spinbutton"
          aria-labelledby={labelledBy}
          aria-describedby={describedBy}
          aria-valuemin={min}
          aria-valuemax={max}
          aria-valuenow={value ?? undefined}
          aria-disabled={disabled}
          disabled={disabled}
          value={text}
          onChange={onTypeText}
          onKeyDown={onKeyDown}
          className={`${valueClass} w-7.75 bg-transparent p-0 text-center`}
        />
      )}
      {/* The halves' column overlaps the unit's top, bottom and right edges by their tap areas. */}
      <div className="-mt-3 -mr-px flex h-12 flex-1 flex-col">
        <StepHalf sign="+" name={moreName} live={canAdd} disabled={disabled} onStep={add} />
        <StepHalf sign="−" name={fewerName} live={canTake} disabled={disabled} onStep={take} />
      </div>
    </div>
  );
}
