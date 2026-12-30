import { describe, expect, it, mock } from "bun:test";
import * as reactDom from "react-dom";
import { renderToStaticMarkup } from "react-dom/server";
import { cancelKey, isCancelHeld } from "./cancel-state";
import type { InboxRun } from "./run";

// The sheet portals into the document body, which a server render has not.
mock.module("react-dom", () => ({ ...reactDom, createPortal: (node: React.ReactNode) => node }));
// The sheet imports React, so it is loaded after the mock replaces react-dom.
const { RowSheet } = await import("./row-sheet");
const { sheetBusy } = await import("./section");

const run: InboxRun = {
  run: "run-1",
  ticket: "FRG-591",
  repo: "alvintoh/forge-wingman",
  pr_url: "https://github.com/alvintoh/forge-wingman/pull/7",
  wait_reason: "",
  updated_at: "2026-12-30T00:00:00Z",
  head_sha: "abc123",
  attempt: 0,
};

function sheet(busy: boolean): string {
  const document = Object.getOwnPropertyDescriptor(globalThis, "document");
  Object.defineProperty(globalThis, "document", {
    configurable: true,
    value: { body: null },
  });
  try {
    return renderToStaticMarkup(
      <RowSheet
        opened={{ run }}
        onClose={() => {}}
        onRetry={() => {}}
        onCancel={() => {}}
        busy={busy}
      />,
    );
  } finally {
    if (document === undefined) {
      Reflect.deleteProperty(globalThis, "document");
    } else {
      Object.defineProperty(globalThis, "document", document);
    }
  }
}

describe("the row sheet's cancel action", () => {
  it("is hidden while a merge, cancel or retry is under way", () => {
    expect(sheet(true)).not.toContain("Cancel run");
  });

  it("is offered again when a failed cancel is not held", () => {
    expect(isCancelHeld({ status: "failed", words: "The surface refused it. Try again." })).toBe(
      false,
    );
    expect(
      sheet(isCancelHeld({ status: "failed", words: "The surface refused it. Try again." })),
    ).toContain("Cancel run");
  });

  it("is hidden for a merging row and an in-flight cancel or retry", () => {
    expect(sheetBusy(run, { [run.run]: { status: "merging", sha: "abc123" } }, {}, {})).toBe(true);
    expect(sheetBusy(run, {}, { [cancelKey(run)]: { status: "sending" } }, {})).toBe(true);
    expect(sheetBusy(run, {}, {}, { [run.run]: { status: "sending" } })).toBe(true);
    expect(sheetBusy(run, {}, { [cancelKey(run)]: { status: "failed", words: "no" } }, {})).toBe(
      false,
    );
    expect(sheetBusy(undefined, {}, {}, {})).toBe(false);
  });
});
