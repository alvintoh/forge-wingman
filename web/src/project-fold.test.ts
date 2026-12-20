import { describe, expect, it } from "bun:test";
import { foldWithChosen } from "./project-fold";

const LIST = ["a", "b", "c", "d", "e"];

describe("foldWithChosen", () => {
  it("keeps the first three when nothing is chosen", () => {
    expect(foldWithChosen(LIST, 3, undefined)).toEqual(["a", "b", "c"]);
  });

  it("keeps the first three when the chosen one is among them", () => {
    expect(foldWithChosen(LIST, 3, "b")).toEqual(["a", "b", "c"]);
  });

  it("lists a chosen one that ranks lower after the first three", () => {
    expect(foldWithChosen(LIST, 3, "e")).toEqual(["a", "b", "c", "e"]);
  });

  it("keeps a list shorter than the fold whole", () => {
    expect(foldWithChosen(["a", "b"], 3, "b")).toEqual(["a", "b"]);
  });
});
