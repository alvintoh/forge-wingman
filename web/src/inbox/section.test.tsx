import { afterAll, describe, expect, it, mock } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { elementsOf, press } from "../element-tree";
import { hookHost } from "../hook-host";
import * as inboxContext from "../inbox-context";
import * as projectFilter from "../project-filter";
import type { InboxRun } from "./run";

const host = hookHost();
const realContext = { ...inboxContext };
const realFilter = { ...projectFilter };
let actions: Record<string, unknown> = {};
mock.module("react", () => host.module);
mock.module("../project-filter", () => ({
  ...realFilter,
  useProjectFilter: () => ({ project: null }),
}));
mock.module("../inbox-context", () => ({
  ...realContext,
  useInbox: () => ({
    state: { status: "ready", runs: [RUN], readAt: 0 },
    refresh: () => {},
    rows: {},
    retries: {},
    cancels: {},
    ...actions,
  }),
}));
const { InboxSection } = await import("./section");
const { InboxRow } = await import("./row");
const { RowSheet } = await import("./row-sheet");
const { KindChips } = await import("./kind-chips");
const { MergeDialog } = await import("./merge-dialog");
const { RetryDialog } = await import("./retry-dialog");
const { CancelDialog } = await import("./cancel-dialog");
const HOOKED = [InboxRow, RowSheet, KindChips, MergeDialog, RetryDialog, CancelDialog];
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("../project-filter", () => realFilter);
  mock.module("../inbox-context", () => realContext);
});

const RUN: InboxRun = {
  run: "run-1",
  ticket: "DEMO-1",
  repo: "acme/widgets",
  pr_url: "https://github.com/acme/widgets/pull/1",
  wait_reason: "front-end",
  updated_at: "2026-12-30T00:30:00Z",
  head_sha: "abc123",
  attempt: 2,
};
const KEY = "run-1#2";

// opened is the row as drawn, and whether its sheet, once opened, holds back Cancel and Retry.
function opened(given: Record<string, unknown>) {
  actions = given;
  host.reset();
  const find = (type: unknown) => {
    const found = elementsOf(host.render(InboxSection), HOOKED).find((el) => el.type === type);
    if (found === undefined) {
      throw new Error("the section did not draw it");
    }
    return found;
  };
  const row = find(InboxRow);
  press(row, "onOpen", RUN);
  return { html: renderToStaticMarkup(row), busy: find(RowSheet).props.busy };
}

describe("the inbox section", () => {
  it("offers no Merge and no Cancel while a merge is being made", () => {
    const { html, busy } = opened({
      rows: { [KEY]: { status: "merging", sha: "abc123", run: RUN } },
    });
    expect(html).toContain("MERGING...");
    expect(html).toContain('aria-disabled="true"');
    expect(html).not.toContain(">MERGE PR<");
    expect(busy).toBe(true);
  });

  it("offers no Cancel on a merged row", () => {
    const { html, busy } = opened({ rows: { [KEY]: { status: "merged", run: RUN } } });
    expect(html).toContain("Merged. Squashed, branch deleted.");
    expect(html).not.toContain(">MERGE PR<");
    expect(busy).toBe(true);
  });

  it("offers both again once a merge failed, and Merge only as a retry that can help", () => {
    const failed = { status: "failed", words: "The merge was not made.", sha: "abc123" };
    const helps = opened({ rows: { [KEY]: { ...failed, retry: true } } });
    expect(helps.html).toContain("RETRY MERGE");
    expect(helps.busy).toBe(false);
    const drawn = (run: Partial<InboxRun>) =>
      renderToStaticMarkup(
        <InboxRow
          run={{ ...RUN, ...run }}
          now={0}
          state={{ status: "failed", words: "The merge was not made.", sha: "abc123", retry: true }}
          cancel={undefined}
          stop={undefined}
          onOpen={() => {}}
          onMerge={() => {}}
          onRetry={() => {}}
          onCompose={() => {}}
        />,
      );
    const moved = drawn({ head_sha: "def456" });
    expect(moved).toContain(">MERGE PR<");
    expect(moved).not.toContain('aria-disabled="true"');
    const blocked = drawn({ draft: true });
    expect(blocked).not.toContain("RETRY MERGE");
    expect(blocked).toContain('aria-disabled="true"');
    const draft = renderToStaticMarkup(
      <InboxRow
        run={{ ...RUN, draft: true }}
        now={0}
        state={{ status: "failed", words: "Still a draft.", sha: "abc123", retry: false }}
        cancel={undefined}
        stop={undefined}
        onOpen={() => {}}
        onMerge={() => {}}
        onRetry={() => {}}
        onCompose={() => {}}
      />,
    );
    expect(draft).toContain("Not merged. Still a draft.");
    expect(draft).toContain('aria-disabled="true"');
  });

  it("holds the sheet's actions back while a cancel or a retry is under way", () => {
    const cancelling = opened({ cancels: { [KEY]: { status: "sending" } } });
    expect(cancelling.html).toContain("Cancelling…");
    expect(cancelling.busy).toBe(true);
    expect(opened({ retries: { [KEY]: { status: "sending" } } }).busy).toBe(true);
    expect(opened({}).busy).toBe(false);
  });
});
