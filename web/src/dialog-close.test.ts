import { describe, expect, it, mock } from "bun:test";
import { whenShut } from "./dialog-close";

describe("whenShut", () => {
  it("runs for a dialog that the close left shut", () => {
    const onShut = mock(() => {});
    whenShut({ open: false }, onShut);
    expect(onShut).toHaveBeenCalledTimes(1);
  });

  it("does not run for a close event that lands after the dialog opened again", () => {
    const onShut = mock(() => {});
    whenShut({ open: true }, onShut);
    expect(onShut).not.toHaveBeenCalled();
  });
});
