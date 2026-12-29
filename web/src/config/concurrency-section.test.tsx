import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import type { Read } from "../stats/use-read";
import { ConcurrencySection } from "./concurrency-section";
import type { ConfigView, PollIntervalView, RunsPerRepoView } from "./types";

const CONFIG: Read<ConfigView> = {
  status: "ready",
  url: "/api/config",
  body: {
    phases: [],
    concurrency: { review_wip: 3, platform_cap: 20 },
    peak_windows: [],
    markers: {},
  },
};
const RUNS_PER_REPO: Read<RunsPerRepoView> = {
  status: "ready",
  url: "/api/runs-per-repo",
  body: { runs_per_repo: 5 },
};

function poll(minutes: number): Read<PollIntervalView> {
  return { status: "ready", url: "/api/poll-interval", body: { poll_minutes: minutes } };
}

function draw(
  pollInterval: Read<PollIntervalView>,
  pollMinutes: number | null,
  reviewWip: string | null = "3",
  config: Read<ConfigView> = CONFIG,
  runsPerRepo: Read<RunsPerRepoView> = RUNS_PER_REPO,
  disabled = false,
): string {
  return renderToStaticMarkup(
    <ConcurrencySection
      config={config}
      runsPerRepo={runsPerRepo}
      pollInterval={pollInterval}
      reviewWip={reviewWip}
      pollMinutes={pollMinutes}
      disabled={disabled}
      onReviewWip={() => {}}
      onPollChoose={() => {}}
    />,
  );
}

describe("the Concurrency section", () => {
  it("names the saved settings and the controls by their labels", () => {
    const html = draw(poll(10), 10);
    expect(html).toContain("Review WIP, Runs per repo and Poll every are saved settings.");
    expect(html).not.toContain("Set on the dispatcher");
    expect(html).toMatch(/<dt id="config-poll-every"[^>]*>Poll every<\/dt>/);
    expect(html).toContain('aria-labelledby="config-poll-every"');
    expect(html).toMatch(/aria-checked="true"[\s\S]*?>10 minutes</);
  });

  it("says runs that plan the same files still run together", () => {
    expect(draw(poll(10), 10)).toContain(
      "Up to this many runs in one repository at once, even when their planned files overlap.",
    );
  });

  it("shows Review WIP first with its helper and the saved value in a stepper", () => {
    const html = draw(poll(10), 10);
    expect(html.indexOf('id="config-review-wip"')).toBeLessThan(html.indexOf(">Runs per repo<"));
    expect(html).toMatch(/<dt id="config-review-wip"[^>]*>Review WIP<\/dt>/);
    expect(html).toContain("open PRs before new runs wait");
    expect(html).toContain('aria-label="More open PRs"');
    expect(html).toContain('aria-label="Fewer open PRs"');
    expect(html).toMatch(
      /aria-labelledby="config-review-wip"[^>]*aria-valuemin="1" aria-valuemax="20" aria-valuenow="3"/,
    );
    // Each half sits in a 44x44 hit area running outward from the seam, never over the value.
    expect(html).toMatch(
      /aria-label="More open PRs"[^>]*class="relative [^"]*before:absolute before:left-0 before:size-11 [^"]*before:bottom-0/,
    );
    expect(html).toMatch(
      /aria-label="Fewer open PRs"[^>]*class="relative [^"]*before:absolute before:left-0 before:size-11 [^"]*before:top-0/,
    );
    // 17px as drawn, and at least 16px so iOS does not zoom the page when the field takes focus.
    expect(html).toMatch(/<input[^>]*role="spinbutton"[^>]*class="[^"]*text-head /);
  });

  it("holds an emptied field rather than snapping back to the saved value", () => {
    const html = draw(poll(10), 10, "");
    expect(html).toMatch(/role="spinbutton"[^>]*value=""/);
    expect(html).not.toContain("Between 1 and 20.");
  });

  it("warns, without refusing, that a Review WIP below Runs per repo makes runs wait", () => {
    expect(draw(poll(10), 10, "3")).toContain(
      "Review WIP 3 is below Runs per repo 5: runs will wait behind reviews.",
    );
    expect(draw(poll(10), 10, "5")).not.toContain("runs will wait behind reviews");
    expect(draw(poll(10), 10, "6")).not.toContain("runs will wait behind reviews");
  });

  it("shows the bounds for a typed Review WIP outside 1 to 20, and says nothing of Runs per repo", () => {
    const html = draw(poll(10), 10, "25");
    expect(html).toContain("Between 1 and 20.");
    expect(html).toContain('aria-valuenow="25"');
    expect(html).toContain('aria-describedby="config-review-wip-help config-review-wip-note"');
    expect(html).not.toContain("runs will wait behind reviews");
    expect(draw(poll(10), 10, "20")).not.toContain("Between 1 and 20.");
    // 0 is below Runs per repo 5 too, but a value that cannot be saved is corrected, not warned.
    const zero = draw(poll(10), 10, "0");
    expect(zero).toContain("Between 1 and 20.");
    expect(zero).not.toContain("runs will wait behind reviews");
  });

  it("corrects a decimal with the bounds, as every other value it cannot save", () => {
    const html = draw(poll(10), 10, "1.5");
    expect(html).toContain("Between 1 and 20.");
    expect(html).toMatch(/value="1\.5"/);
    expect(draw(poll(10), 10, "abc")).toContain("Between 1 and 20.");
  });

  it("hides the stepper while Review WIP is unread", () => {
    const html = draw(poll(10), 10, null);
    expect(html).toContain("Review WIP");
    expect(html).not.toContain('aria-labelledby="config-review-wip"');
    expect(html).not.toContain('aria-label="More open PRs"');
  });

  it("makes the stepper and Poll every inactive while the page saves", () => {
    const html = draw(poll(10), 10, "3", CONFIG, RUNS_PER_REPO, true);
    expect(html).toMatch(/aria-valuenow="3"[^>]*aria-disabled="true"[^>]*disabled=""/);
    expect(html).toContain(
      'role="radiogroup" aria-labelledby="config-poll-every" aria-disabled="true"',
    );
  });

  it("ticks 15 minutes, the interval the endpoint answers before one is saved", () => {
    expect(draw(poll(15), 15)).toMatch(/aria-checked="true"[\s\S]*?>15 minutes</);
  });

  it("draws the poll control inactive with nothing ticked while the interval loads", () => {
    const html = draw({ status: "loading" }, null, null);
    expect(html).toContain('aria-busy="true"');
    expect(html).toContain("Reading the concurrency…");
    expect(html).not.toContain("saved settings");
    expect(html).toContain(
      'role="radiogroup" aria-labelledby="config-poll-every" aria-disabled="true"',
    );
    expect(html).not.toContain('aria-checked="true"');
  });

  it("hides the controls with the rows when the interval cannot be read", () => {
    const html = draw({ status: "error", url: "/api/poll-interval" }, null, null);
    expect(html).toContain("The concurrency could not be read.");
    expect(html).not.toContain("radiogroup");
    expect(html).not.toContain("Review WIP");
  });

  it("hides the controls when another of its reads fails", () => {
    const html = draw(poll(15), 15, "3", { status: "error", url: "/api/config" });
    expect(html).toContain("The concurrency could not be read.");
    expect(html).not.toContain("radiogroup");
  });
});
