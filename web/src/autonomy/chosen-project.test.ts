import { describe, expect, it } from "bun:test";
import pooled from "../../fixtures/autonomy.json";
import { chosenProject } from "./chosen-project";
import { isAutonomy } from "./guard";
import type { AutonomyView, MergeState } from "./types";

const PROJECTS = [
  { repository: "acme/gadgets", effective: false, reason: "repository-off" },
  { repository: "acme/widgets", effective: true, reason: "on" },
];

function view(merge: Partial<MergeState> = {}, projects: unknown = PROJECTS): AutonomyView {
  return {
    auto_merge: { ...pooled.auto_merge, ...merge },
    auto_merge_projects: projects,
    rewrite: pooled.rewrite,
  };
}

describe("chosenProject", () => {
  it("reads each project's own state, whatever case its name is spelt in", () => {
    expect(chosenProject(view(), "Acme/Widgets")).toMatchObject({ effective: true, reason: "on" });
    expect(chosenProject(view(), "ACME/gadgets")).toMatchObject({
      effective: false,
      reason: "repository-off",
    });
  });

  it("reads a project the answer does not list as off, even while auto-merge is on", () => {
    expect(chosenProject(view(), "acme/sprockets")).toMatchObject({
      effective: false,
      reason: "repository-off",
    });
  });

  it("gives an unlisted project the hold every project is under", () => {
    for (const reason of ["switch-off", "switch-unread", "escaped"]) {
      const held = view({ effective: false, reason }, []);
      expect(chosenProject(held, "acme/widgets")).toMatchObject({ effective: false, reason });
    }
  });

  it("reads every project as off from an answer with no project states, or malformed ones", () => {
    const malformed = [{ repository: "acme/widgets", effective: 1, reason: "on" }];
    for (const projects of [undefined, null, {}, malformed]) {
      const answer = { ...view(), auto_merge_projects: projects };
      expect(isAutonomy(answer)).toBe(true);
      expect(chosenProject(answer, "acme/widgets")).toMatchObject({
        effective: false,
        reason: "repository-off",
      });
    }
  });

  it("reads the project's own trailing window from the page's own read", () => {
    const own = pooled.rewrite.by_repo.find((row) => row.repo === "acme/widgets");
    expect(own?.tiles[0]?.asked).toBe(30);
    expect(chosenProject(view(), "Acme/Widgets").tile).toEqual(own?.tiles[0] as never);
  });

  it("has no window for a project with no measured PR, or figures it cannot read", () => {
    expect(chosenProject(view(), "acme/sprockets").tile).toBeUndefined();
    expect(chosenProject({ ...view(), rewrite: null }, "acme/widgets").tile).toBeUndefined();
  });
});
