import { describe, expect, it } from "bun:test";
import { createRef, type ReactElement } from "react";
import { CloseButton } from "./close-button";

describe("CloseButton", () => {
  it("hands its ref to the button, so a sheet can focus it", () => {
    const ref = createRef<HTMLButtonElement>();
    const button = CloseButton({ ref }) as ReactElement<{ ref?: unknown }>;
    expect(button.type).toBe("button");
    expect(button.props.ref).toBe(ref);
  });
});
