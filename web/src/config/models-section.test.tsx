import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import type { Read } from "../stats/use-read";
import type { ModelChoiceView, ShownModels } from "./model-choice";
import { ModelsSection } from "./models-section";
import type { ConfigView, PeakView } from "./types";

const OPTIONS = ["deepseek-v4.1-flash", "muse-spark-1.3", "glm-5.3"];

const CONFIG: Read<ConfigView> = {
  status: "ready",
  url: "/api/config",
  body: {
    phases: [],
    concurrency: { review_wip: 3, platform_cap: 20 },
    markers: {},
    peak_windows: [
      { model: "muse-spark-1.3", peak: null, priced: true },
      { model: "glm-5.3", peak: null, priced: false },
    ],
  },
};
const PEAK: Read<PeakView> = { status: "ready", url: "/api/peak", body: { mode: "always" } };
const CHOICE: Read<ModelChoiceView> = {
  status: "ready",
  url: "/api/model-choice",
  body: {
    plan: "muse-spark-1.3",
    build: "deepseek-v4.1-flash",
    review: "glm-5.3",
    options: OPTIONS,
    invalid: [],
  },
};
const SHOWN: ShownModels = {
  plan: "muse-spark-1.3",
  build: "deepseek-v4.1-flash",
  review: "glm-5.3",
};

function draw(
  over: {
    config?: Read<ConfigView>;
    choice?: Read<ModelChoiceView>;
    models?: ShownModels | null;
    disabled?: boolean;
  } = {},
): string {
  return renderToStaticMarkup(
    <ModelsSection
      config={over.config ?? CONFIG}
      peak={PEAK}
      choice={over.choice ?? CHOICE}
      models={over.models === undefined ? SHOWN : over.models}
      avoidPeak={false}
      disabled={over.disabled ?? false}
      onChoose={() => {}}
      onToggle={() => {}}
    />,
  );
}

describe("the Models section", () => {
  it("says where the models come from and draws a dropdown for each phase in run order", () => {
    const html = draw();
    expect(html).toContain("Models come from OpenCode Go.");
    expect(html).toContain("New models arrive weekly, never as a default.");
    const names = [...html.matchAll(/aria-label="(\w+) model"/g)].map(([, name]) => name);
    expect(names).toEqual(["Plan", "Build", "Review"]);
  });

  it("shows each phase's model and the peak window of the model it shows", () => {
    const html = draw({ models: { ...SHOWN, plan: "glm-5.3" } });
    const lines = [...html.matchAll(/<dd class="col-span-2 text-ink2">([^<]*)</g)].map(
      ([, line]) => line,
    );
    expect(lines).toEqual([
      "Not priced by the plan",
      "No peak window is known",
      "Not priced by the plan",
    ]);
  });

  it("hands each phase's list the markers the configuration read holds", () => {
    const config: Read<ConfigView> = {
      ...CONFIG,
      body: { ...CONFIG.body, markers: { "glm-5.3": "price_changed" } },
    };
    expect(draw({ config }).match(/>Price changed<\/span>/g)).toHaveLength(3);
    expect(draw()).not.toContain("Price changed");
  });

  it("draws every list shut", () => {
    expect(draw().match(/aria-expanded="false"/g)).toHaveLength(3);
  });

  it("shows a stored model that is no longer offered", () => {
    const html = draw({ models: { ...SHOWN, build: "retired-model" } });
    expect(html).toContain("Retired Model");
    expect(html.match(/No longer offered/g)).toHaveLength(1);
  });

  it("lists every model read in each phase's list", () => {
    expect(draw().match(/role="option"/g)).toHaveLength(OPTIONS.length * 3);
  });

  it("says the models are being read and keeps the dropdowns inactive while they are", () => {
    const html = draw({ choice: { status: "loading" }, models: null });
    expect(html).toContain("Reading the models…");
    expect(html).toContain("Models come from OpenCode Go.");
    expect(html).toContain("New models arrive weekly, never as a default.");
    expect(html.match(/<button[^>]*role="combobox"[^>]*disabled=""/g)).toHaveLength(3);
  });

  it("draws no peak line for a phase whose model is not known yet", () => {
    const html = draw({ choice: { status: "loading" }, models: null });
    expect(html).not.toContain("col-span-2");
  });

  it("is busy while either read is loading, and not once they have answered", () => {
    expect(draw({ choice: { status: "loading" }, models: null })).toContain('aria-busy="true"');
    expect(draw()).toContain('aria-busy="false"');
  });

  it("is not reading once both reads have answered", () => {
    expect(draw()).not.toContain("Reading the models…");
  });

  it("keeps the two provenance lines and says the models could not be read when either read fails", () => {
    for (const over of [
      { choice: { status: "error", url: "/api/model-choice" } as const, models: null },
      { config: { status: "error", url: "/api/config" } as const },
    ]) {
      const html = draw(over);
      expect(html).toContain("The models could not be read.");
      expect(html).toContain("Models come from OpenCode Go.");
      expect(html).toContain("New models arrive weekly, never as a default.");
      expect(html).not.toContain('role="combobox"');
    }
  });

  it("keeps the dropdowns inactive while the page saves", () => {
    expect(
      draw({ disabled: true }).match(/<button[^>]*role="combobox"[^>]*disabled=""/g),
    ).toHaveLength(3);
  });
});
