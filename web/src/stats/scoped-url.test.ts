import { describe, expect, it } from "bun:test";
import { readFor, scopedUrl } from "./scoped-url";
import type { Read } from "./use-read";

describe("scopedUrl", () => {
  it("leaves the path as it is for every project", () => {
    expect(scopedUrl("/api/run-success", null)).toBe("/api/run-success");
  });

  it("names the repository in an encoded repo parameter", () => {
    expect(scopedUrl("/api/no-touch", "acme/widgets")).toBe("/api/no-touch?repo=acme%2Fwidgets");
  });
});

describe("readFor", () => {
  const url = "/api/no-touch?repo=acme%2Fwidgets";

  it("shows the answer for the url asked for", () => {
    const read: Read<number> = { status: "ready", body: 1, url };
    expect(readFor(read, url)).toBe(read);
  });

  it("shows another url's answer as still loading", () => {
    const read: Read<number> = { status: "ready", body: 1, url: "/api/no-touch" };
    expect(readFor(read, url)).toEqual({ status: "loading" });
  });

  it("shows another url's failure as still loading", () => {
    expect(readFor({ status: "error", url: "/api/no-touch" }, url)).toEqual({ status: "loading" });
  });
});
