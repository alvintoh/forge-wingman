import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { ChartHeader } from "./chart-card";

describe("ChartHeader", () => {
  it("lets a long aside shrink and break instead of widening its row", () => {
    const html = renderToStaticMarkup(
      <ChartHeader title="Trend" aside={"x".repeat(70)} padx={0} />,
    );
    expect(html).toMatch(/<p class="min-w-0 [^"]*break-words/);
  });
});
