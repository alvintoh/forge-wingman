import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import type { RowState } from "./merge-state";
import { InboxRow } from "./row";
import type { InboxRun } from "./run";

const run: InboxRun = {
  run: "run-1",
  ticket: "FRG-591",
  repo: "alvintoh/forge-wingman",
  pr_url: "https://github.com/alvintoh/forge-wingman/pull/7",
  wait_reason: "front-end",
  updated_at: "2026-12-30T00:00:00Z",
  head_sha: "abc123",
  attempt: 0,
};

function row(state: RowState | undefined, over: Partial<InboxRun> = {}): string {
  return renderToStaticMarkup(
    <InboxRow
      run={{ ...run, ...over }}
      now={Date.parse("2026-12-30T12:00:00Z")}
      state={state}
      cancel={undefined}
      stop={undefined}
      onOpen={() => {}}
      onMerge={() => {}}
      onRetry={() => {}}
      onCompose={() => {}}
    />,
  );
}

describe("a row with a failed cancel", () => {
  it("says it was not cancelled and offers its actions again", () => {
    const html = renderToStaticMarkup(
      <InboxRow
        run={run}
        now={Date.parse("2026-12-30T12:00:00Z")}
        state={undefined}
        cancel={{ status: "failed", words: "The surface refused it. Try again." }}
        stop={undefined}
        onOpen={() => {}}
        onMerge={() => {}}
        onRetry={() => {}}
        onCompose={() => {}}
      />,
    );
    expect(html).toContain("Not cancelled. The surface refused it. Try again.");
    expect(html).not.toContain('aria-disabled="true"');
  });
});

describe("a merging row", () => {
  it("reads MERGING... with no Merge or Cancel action", () => {
    const html = row({ status: "merging", sha: "abc123" });
    expect(html).toContain("MERGING...");
    expect(html).toContain("squash in progress");
    expect(html).toContain('aria-disabled="true"');
    expect(html).not.toContain(">MERGE PR<");
    expect(html).not.toContain("Cancel");
  });

  it("reads RETRY MERGE only where a retry can help", () => {
    const retry = row({
      status: "failed",
      words: "GitHub refused the merge: Pull Request is not mergeable",
      sha: "abc123",
      retry: true,
    });
    expect(retry).toContain(">RETRY MERGE<");
    expect(retry).toContain("Not merged. GitHub refused the merge");

    const refused = row({
      status: "failed",
      words: "The checks are not green.",
      sha: "abc123",
      retry: false,
    });
    expect(refused).toContain(">MERGE PR<");
    expect(refused).toContain('aria-disabled="true"');
    expect(refused).not.toContain("RETRY MERGE");
  });
});
