import { describe, expect, it } from "bun:test";
import { afterFailure, type Read } from "./use-read";

const ready: Read<string> = { status: "ready", body: "held", url: "/api/config" };

describe("afterFailure", () => {
  it("keeps the answer when reading the same url again fails", () => {
    expect(afterFailure(ready, "/api/config")).toBe(ready);
  });

  it("is an error when the held answer is for another url", () => {
    expect(afterFailure(ready, "/api/config?repo=a")).toEqual({
      status: "error",
      url: "/api/config?repo=a",
    });
  });

  it("is an error when nothing was read yet", () => {
    expect(afterFailure({ status: "loading" }, "/api/config")).toEqual({
      status: "error",
      url: "/api/config",
    });
  });
});
