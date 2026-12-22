import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { EMPTY_FORM, formView, withStaged } from "../config/save-state";
import { SavePair, SettingsCard } from "./config";

const SAVED = {
  autoMerge: null,
  avoidPeak: null,
  models: null,
  runsAtOnce: null,
  reviewWip: null,
  pollMinutes: 15,
};

function noop() {}

describe("the Configuration card", () => {
  it("hands the Poll every control the interval the form shows", () => {
    const view = formView(SAVED, withStaged(EMPTY_FORM, "pollMinutes", 10, 15), false);
    const html = renderToStaticMarkup(
      <SettingsCard
        autonomy={{ status: "loading" }}
        peak={{ status: "loading" }}
        runsAtOnce={{ status: "loading" }}
        config={{
          status: "ready",
          url: "/api/config",
          body: {
            phases: [],
            concurrency: { review_wip: 3, platform_cap: 20 },
            peak_windows: [],
            markers: {},
          },
        }}
        choice={{ status: "loading" }}
        runsPerRepo={{ status: "ready", url: "/api/runs-per-repo", body: { runs_per_repo: 5 } }}
        pollInterval={{ status: "ready", url: "/api/poll-interval", body: { poll_minutes: 15 } }}
        form={{
          ...view,
          saving: false,
          toggle: noop,
          setModel: noop,
          setRunsAtOnce: noop,
          setReviewWip: noop,
          setPollMinutes: noop,
        }}
      />,
    );
    expect(html).toMatch(/aria-checked="true"[^>]*data-minutes="10"/);
    expect(html).toMatch(/aria-checked="false"[^>]*data-minutes="15"/);
  });
});

describe("the SAVE pair", () => {
  function pair(changed: boolean, valid: boolean, saving = false): string {
    return renderToStaticMarkup(
      <SavePair form={{ changed, valid, saving }} statusId="status" onBack={noop} onSave={noop} />,
    );
  }

  it("keeps SAVE active only when a change is staged and every value is valid", () => {
    expect(pair(true, true)).toContain('aria-disabled="false"');
    expect(pair(false, true)).toContain('aria-disabled="true"');
    expect(pair(true, false)).toContain('aria-disabled="true"');
    expect(pair(true, true, true)).toContain('aria-disabled="true"');
  });

  it("makes BACK inactive only while the page saves", () => {
    expect(pair(true, true, true)).toMatch(/<button[^>]*disabled=""[^>]*><span[^>]*>BACK</);
    expect(pair(true, true)).not.toMatch(/<button[^>]*disabled=""[^>]*><span[^>]*>BACK</);
  });
});
