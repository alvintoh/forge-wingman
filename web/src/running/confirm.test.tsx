import { afterAll, describe, expect, it, mock } from "bun:test";
import { elementsOf } from "../element-tree";
import { hookHost } from "../hook-host";
import * as projectFilter from "../project-filter";
import type { Project } from "../project-list";
import type { RunningRun } from "./run";

const host = hookHost();
const realFilter = { ...projectFilter };
mock.module("react", () => host.module);
mock.module("../project-filter", () => ({
  ...realFilter,
  useProjectFilter: () => ({ project: null }),
}));
const { RunningList, RunningSection } = await import("./section");
const { RemoveConfirm } = await import("../confirm-dialog");
const { CancelDialog } = await import("../inbox/cancel-dialog");
afterAll(() => {
  mock.module("react", () => host.restored);
  mock.module("../project-filter", () => realFilter);
});

const RUN: RunningRun = {
  run: "run-1",
  attempt: 2,
  ticket: "ACM-44",
  repo: "acme/tide-clock",
  stage: "building",
  claimed_at: "2026-12-30T00:30:00Z",
  title: "",
  limit_minutes: 120,
};

// asked presses run's bin and answers the confirm it opens, and the runs then sent for removal.
function asked(run: RunningRun) {
  host.reset();
  const sent: RunningRun[] = [];
  const draw = () =>
    elementsOf(
      host.render(() =>
        RunningSection({
          read: {
            state: {
              status: "ready",
              runs: [run],
              removed: [],
              readAt: 1,
              askedAt: 1,
              stale: false,
            },
            fetching: false,
            refresh: () => {},
            retry: () => {},
            standingOf: () => undefined,
            remove: async (one) => void sent.push(one as RunningRun),
          },
          projects: {
            status: "ready",
            total: 0,
            projects: [] as Project[],
            readAt: 1,
            stale: false,
          },
          refresh: { readAt: 1, stale: false, fetching: false, now: 1, ask: () => {} },
          className: "",
        }),
      ),
      [RunningList, RemoveConfirm],
    );
  const find = (type: unknown) => draw().find((el) => el.type === type);
  expect(find(RemoveConfirm)).toBeUndefined();
  find(RunningList)?.props.removal.ask(run);
  return { confirm: find(RemoveConfirm)?.props, sent };
}

describe("removing a running build", () => {
  it("asks first, and sends only what REMOVE confirms", () => {
    const { confirm, sent } = asked(RUN);
    expect(confirm.title).toBe("Remove this build?");
    expect(confirm.who).toBe("tide-clock · ACM-44");
    expect(confirm.words).toBe(
      "The build stops and its unsaved work is lost. Its ticket goes on hold.",
    );
    expect(sent).toEqual([]);
    confirm.onConfirm();
    expect(sent).toEqual([RUN]);
  });

  it("says a build has already ended only when the run recorded it", () => {
    expect(asked({ ...RUN, ended: true }).confirm.words).toBe(
      "This build has already ended. Its ticket goes on hold.",
    );
    expect(asked({ ...RUN, ended: "unknown" }).confirm.words).toContain("The build stops");
  });
});

describe("taking a run off the inbox", () => {
  const words = (prUrl: string) =>
    CancelDialog({
      opened: { run: { ...RUN, pr_url: prUrl, updated_at: "", attempt: 0 } },
      onClose: () => {},
      onConfirm: () => {},
    }).props;

  it("says what stays, by whether the run has a pull request", () => {
    expect(words("https://github.com/acme/widgets/pull/1").title).toBe("Remove this run?");
    expect(words("https://github.com/acme/widgets/pull/1").words).toBe(
      "It leaves this list. Its pull request stays open on GitHub, unchanged.",
    );
    expect(words("").words).toBe("It leaves this list. Nothing else changes.");
  });
});
