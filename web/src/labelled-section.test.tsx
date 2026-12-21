import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { LabelledSection } from "./labelled-section";

describe("LabelledSection", () => {
  it("truncates a long label and keeps it whole in a title, so it cannot wrap", () => {
    const label = "an-organisation-with-a-long-name/a-repository-with-a-long-name";
    const html = renderToStaticMarkup(
      <LabelledSection id="x" label={label}>
        {null}
      </LabelledSection>,
    );
    expect(html).toContain(`title="${label}"`);
    expect(html).toMatch(/<h2[^>]*class="[^"]*\bmin-w-0 truncate\b/);
  });
});
