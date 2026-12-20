import { describe, expect, it } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { RepositoryField } from "./add-project";

describe("RepositoryField", () => {
  it("tells the user to install Forge Wingman's GitHub App on the repository", () => {
    const markup = renderToStaticMarkup(
      <RepositoryField repository="" valid={false} helperId="h" onChange={() => {}} />,
    ).replaceAll("&#x27;", "'");
    expect(markup).toContain(
      ">Type owner/name. Forge Wingman's GitHub App must be installed on it first.<",
    );
  });
});
