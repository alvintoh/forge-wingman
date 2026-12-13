import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { RemoveConfirm } from "./remove-project";
import type { RemovalStatus } from "./remove-state";

function confirm(status: RemovalStatus): string {
  return renderToStaticMarkup(
    <RemoveConfirm
      repository="alvintoh/forge-octant"
      words="It leaves this list."
      status={status}
      titleId="t"
      whoId="w"
      wordsId="p"
      backRef={null}
      actionRef={null}
      onBack={() => {}}
      onConfirm={() => {}}
    />,
  );
}

// action is the markup of the pair's second button, the removal.
function action(html: string): string {
  const buttons = html.match(/<button[^>]*>.*?<\/button>/g) ?? [];
  return buttons.find((b) => !b.includes("BACK")) ?? "";
}

describe("RemoveConfirm", () => {
  it("asks to remove the named repository, with BACK and REMOVE PROJECT", () => {
    const html = confirm("idle");
    expect(html).toContain("Remove this project?");
    expect(html).toContain("alvintoh/forge-octant");
    expect(html).toContain(">BACK<");
    expect(action(html)).toContain(">REMOVE PROJECT<");
    expect(action(html)).not.toContain('disabled=""');
    expect(html).not.toContain('role="alert"');
  });

  it("reads REMOVING... and is disabled while the removal is sent", () => {
    const button = action(confirm("removing"));
    expect(button).toContain(">REMOVING...<");
    expect(button).toContain('disabled=""');
  });

  it("says the removal was not made, with the action live again", () => {
    const html = confirm("failed");
    expect(html).toContain(
      '<p role="alert" class="mt-2.5 text-label leading-4.5 text-pretty text-stop">The removal was not made. Nothing changed; try again.</p>',
    );
    expect(action(html)).not.toContain('disabled=""');
  });
});
