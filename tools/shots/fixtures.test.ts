import { afterAll, describe, expect, test } from "bun:test";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { FixtureApi, fixtureFile } from "./fixtures";

const cleanup: string[] = [];

afterAll(() => {
  for (const dir of cleanup) {
    rmSync(dir, { recursive: true, force: true });
  }
});

function tempFixtures(files: Record<string, string>): string {
  const dir = mkdtempSync(join(tmpdir(), "shots-fixtures-"));
  cleanup.push(dir);
  for (const [name, body] of Object.entries(files)) {
    writeFileSync(join(dir, name), body);
  }
  return dir;
}

describe("fixtureFile", () => {
  test("maps a route to its file", () => {
    expect(fixtureFile("/api/inbox")).toBe("inbox.json");
    expect(fixtureFile("/api/projects/options")).toBe("projects-options.json");
    expect(fixtureFile("/api/runs-per-repo/")).toBe("runs-per-repo.json");
  });

  test("maps a read narrowed to a repository to that repository's file", () => {
    expect(fixtureFile("/api/no-touch", "?repo=acme%2Fwidgets")).toBe("no-touch@acme-widgets.json");
    expect(fixtureFile("/api/no-touch", "?repo=")).toBe("no-touch.json");
    expect(fixtureFile("/api/no-touch", "?page=2")).toBe("no-touch.json");
  });

  test("answers null outside the API", () => {
    expect(fixtureFile("/stats")).toBeNull();
    expect(fixtureFile("/api/")).toBeNull();
  });
});

describe("FixtureApi", () => {
  test("serves a fixture and records a route it lacks", () => {
    const api = new FixtureApi(tempFixtures({ "inbox.json": '{"runs":[]}' }));
    expect(api.get("/api/inbox")).toBe('{"runs":[]}');
    expect(api.get("/api/autonomy")).toBeNull();
    expect(api.get("/api/autonomy")).toBeNull();
    expect([...api.missing]).toEqual([["/api/autonomy", 2]]);
  });

  test("records a narrowed read it lacks with its query", () => {
    const api = new FixtureApi(tempFixtures({ "no-touch.json": "{}" }));
    expect(api.get("/api/no-touch", "?repo=acme%2Fwidgets")).toBeNull();
    expect([...api.missing]).toEqual([["/api/no-touch?repo=acme%2Fwidgets", 1]]);
  });

  test("fails at startup on a fixture that is not JSON", () => {
    const dir = tempFixtures({ "inbox.json": "{not json" });
    expect(() => new FixtureApi(dir)).toThrow("is not valid JSON");
  });
});
