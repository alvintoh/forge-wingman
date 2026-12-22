import { useEffect, useState } from "react";
import type { Read } from "../stats/use-read";
import { MODEL_PHASES, isShownStale, listChoices } from "./model-choice";
import type { ModelChoiceView, ModelPhase, ShownModels } from "./model-choice";
import { SHUT, choose, optionId, pressed, pressedOutside, toggled } from "./model-list";
import type { ListState } from "./model-list";
import { ModelSelect } from "./model-select";
import { SwitchRow } from "./switch";
import { peakText } from "./types";
import type { ConfigView, Markers, PeakView } from "./types";

type ModelsSectionProps = {
  config: Read<ConfigView>;
  peak: Read<PeakView>;
  choice: Read<ModelChoiceView>;
  // Each phase's model as shown: the staged one, else the saved one; null until the models are read.
  models: ShownModels | null;
  // Avoid peak hours as shown: the staged value, else the saved one; null until the mode is read.
  avoidPeak: boolean | null;
  disabled: boolean;
  onChoose: (phase: ModelPhase, model: string) => void;
  onToggle: () => void;
};

function peakLine(view: ConfigView, model: string): string {
  const priced = view.peak_windows.find((entry) => entry.model === model);
  return priced === undefined ? "No peak window is known" : peakText(priced);
}

const NO_MARKERS: Markers = {};

const PEAK_SENTENCE = {
  on: "Plan and build runs wait while their model's peak window is open, so they avoid the peak price.",
  off: "Runs start at any hour, including the peak window.",
} as const;

// focusSelect puts focus back on a phase's combobox, which a press may not have focused (Safari).
function focusSelect(phase: ModelPhase) {
  document.querySelector<HTMLElement>(`[data-model-select="${phase}"] [role="combobox"]`)?.focus();
}

/**
 * ModelsSection lists the phases in the order they run, each a dropdown of the model it runs and
 * under it that model's peak window, then the Avoid peak hours switch that acts on those windows.
 * One list is open at a time; a choice, Escape, Tab and a press outside close it.
 */
export function ModelsSection({
  config,
  peak,
  choice,
  models,
  avoidPeak,
  disabled,
  onChoose,
  onToggle,
}: ModelsSectionProps) {
  const [list, setList] = useState<ListState>(SHUT);
  const reads = [config, choice];
  const failed = reads.some((read) => read.status === "error");
  const loading = !failed && reads.some((read) => read.status === "loading");
  const view = choice.status === "ready" ? choice.body : null;
  const open = list.phase !== null;

  useEffect(() => {
    if (!open) {
      return;
    }
    function onPress(event: PointerEvent) {
      const select =
        event.target instanceof Element ? event.target.closest("[data-model-select]") : null;
      setList((was) => pressedOutside(was, select?.getAttribute("data-model-select") ?? null));
    }
    document.addEventListener("pointerdown", onPress);
    return () => document.removeEventListener("pointerdown", onPress);
  }, [open]);

  // The active option stays in view as the arrow keys move it through a list that scrolls.
  useEffect(() => {
    if (list.phase !== null && list.active >= 0) {
      document
        .getElementById(optionId(list.phase, list.active))
        ?.scrollIntoView({ block: "nearest" });
    }
  }, [list]);

  function choices(phase: ModelPhase) {
    return listChoices(view, models, phase);
  }

  function toggle(phase: ModelPhase) {
    setList((was) => toggled(was, phase, choices(phase)));
    focusSelect(phase);
  }

  function press(phase: ModelPhase, key: string): boolean {
    const result = pressed(list, phase, key, choices(phase));
    setList(result.state);
    if (result.choose !== null) {
      onChoose(phase, result.choose);
    }
    return result.handled;
  }

  function onOption(phase: ModelPhase, model: string) {
    choose(phase, model, { shut: () => setList(SHUT), onChoose, focus: focusSelect });
  }

  return (
    <section
      aria-labelledby="config-models"
      aria-busy={loading || peak.status === "loading"}
      className="border-t border-hair pt-3.5 pb-5"
    >
      <h2
        id="config-models"
        className="flex min-h-11 items-center text-body font-semibold text-ink"
      >
        Models
      </h2>
      <p className="text-label leading-5 text-ink2">Models come from OpenCode Go.</p>
      <p className="text-label leading-5 text-ink2">
        New models arrive weekly, never as a default.
      </p>
      {failed ? (
        <p role="alert" className="min-h-42 text-label leading-5 text-ink2 min-[451px]:min-h-33">
          The models could not be read.
        </p>
      ) : (
        <>
          {loading && (
            <p role="status" className="text-label leading-5 text-ink2">
              Reading the models…
            </p>
          )}
          <dl className="mt-1 space-y-[15px]">
            {MODEL_PHASES.map((phase) => {
              const model = models?.[phase] ?? null;
              return (
                <div
                  key={phase}
                  className="grid grid-cols-[auto_minmax(0,1fr)] items-center gap-x-4 gap-y-[13px] text-label leading-4.5"
                >
                  <dt className="text-ink2 capitalize">{phase}</dt>
                  <dd className="ml-auto w-full max-w-65">
                    <ModelSelect
                      phase={phase}
                      model={model}
                      options={view?.options ?? []}
                      markers={config.status === "ready" ? config.body.markers : NO_MARKERS}
                      open={list.phase === phase}
                      active={list.active}
                      disabled={disabled || model === null}
                      stale={isShownStale(view, models, phase)}
                      onToggle={toggle}
                      onKey={press}
                      onChoose={onOption}
                    />
                  </dd>
                  {config.status === "ready" && model !== null && (
                    <dd className="col-span-2 text-ink2">{peakLine(config.body, model)}</dd>
                  )}
                </div>
              );
            })}
          </dl>
        </>
      )}
      <div className="mt-1">
        <SwitchRow
          name="Avoid peak hours"
          level="h3"
          on={avoidPeak}
          disabled={disabled}
          onToggle={onToggle}
        >
          {peak.status === "loading" && (
            <p role="status" className="min-h-10">
              Reading the peak mode…
            </p>
          )}
          {peak.status === "error" && (
            <p role="alert" className="min-h-10">
              The peak mode could not be read.
            </p>
          )}
          {avoidPeak !== null && (
            <p className="min-h-10">{avoidPeak ? PEAK_SENTENCE.on : PEAK_SENTENCE.off}</p>
          )}
        </SwitchRow>
      </div>
    </section>
  );
}
