import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import type { MergeState, AutonomyView } from "../autonomy/types";
import type { Read } from "../stats/use-read";
import { AutoMergeSection } from "./auto-merge-section";

const MERGE: MergeState = {
  switch_on: true,
  rate_value: "12.2%",
  guideline: "20.0%",
  window: 30,
  effective: true,
  reason: "on",
  rate_reason: "on",
  escaped_pr: 0,
  escaped_repo: "",
  escaped_by: 0,
  escaped_reason: "",
  escape_days: 7,
};

const VIEW: Read<AutonomyView> = {
  status: "ready",
  url: "/api/autonomy",
  body: { auto_merge: MERGE },
};

function draw(on: boolean | null, read: Read<AutonomyView> = VIEW): string {
  return renderToStaticMarkup(
    <AutoMergeSection read={read} on={on} disabled={false} onToggle={() => {}} />,
  );
}

describe("the Auto-merge section", () => {
  it("says any size merges itself and front-end changes follow each project's switch while on", () => {
    expect(draw(true)).toContain(
      "<p>Any size merges itself while this and the project&#x27;s own auto-merge are on. Front-end changes follow each project&#x27;s own switch.</p>",
    );
  });

  it("says every PR waits for the owner while the switch is off", () => {
    expect(draw(false)).toContain("<p>Every PR waits for you to merge it.</p>");
  });

  it("words a switch that is on for no project, never the raw token", () => {
    const html = draw(true, {
      status: "ready",
      url: "/api/autonomy",
      body: { auto_merge: { ...MERGE, effective: false, reason: "repository-off" } },
    });
    expect(html).toContain(">Off: not switched on for any project; 12.2% rewrite rate");
    expect(html).not.toContain("repository-off");
  });

  it("renders the rate line from the saved state while the switch is staged off", () => {
    expect(draw(false)).toContain(
      '<p class="text-label leading-5 text-ink2">On: 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline</p>',
    );
  });
});
