import { describe, expect, it } from "bun:test";
import { useState } from "react";
import { renderToString } from "react-dom/server";
import { useOpenWhile } from "./use-open-while";

describe("useOpenWhile", () => {
  it("offers Details shut after a read that had nothing to show", () => {
    // Each read is one more render of the same row.
    function Row({ reads }: { reads: boolean[] }) {
      const [at, setAt] = useState(0);
      const [open] = useOpenWhile(reads[at] === true, true);
      if (at < reads.length - 1) {
        setAt(at + 1);
      }
      return open ? "open" : "shut";
    }
    expect(renderToString(<Row reads={[true, true]} />)).toBe("open");
    expect(renderToString(<Row reads={[true, false, true]} />)).toBe("shut");
  });
});
