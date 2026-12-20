import { describe, expect, it } from "bun:test";
import { type ComponentProps, isValidElement, type ReactElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { ProjectFilterRows } from "./project-filter-card";
import { ProjectFilterDisclosureCard } from "./project-filter-disclosure";
import type { Project, ProjectsState } from "./project-list";

const PROJECTS: Project[] = ["alpha", "bravo", "charlie", "delta", "echo"].map((name) => ({
  repository: `alvintoh/${name}`,
  linear_project: "P",
  added_at: "2026-10-01T00:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
}));
const STATE: ProjectsState = {
  status: "ready",
  total: 5,
  projects: PROJECTS,
  readAt: 0,
  stale: false,
};

type Over = {
  open?: boolean;
  known?: Project;
  onChoose?: (repository: string | null) => void;
  onClose?: () => void;
};

function cardProps({
  open = false,
  known,
  onChoose = () => {},
  onClose = () => {},
}: Over = {}): ComponentProps<typeof ProjectFilterDisclosureCard> {
  return {
    state: STATE,
    retry: () => {},
    known,
    onChoose,
    open,
    listId: "list",
    onToggle: () => {},
    onClose,
  };
}

function card(over: Over = {}): string {
  return renderToStaticMarkup(<ProjectFilterDisclosureCard {...cardProps(over)} />);
}

// toggle is the markup of the disclosure's own button.
function toggle(html: string): string {
  return html.match(/<button type="button" aria-expanded=[^>]*>.*?<\/button>/)?.[0] ?? "";
}

// hostElements lists the elements a tree holds without calling any component, so a test reaches
// the props the card hands a child that keeps state of its own.
function hostElements(node: unknown): ReactElement<Record<string, unknown>>[] {
  if (Array.isArray(node)) {
    return node.flatMap(hostElements);
  }
  if (typeof node !== "object" || node === null || !isValidElement<Record<string, unknown>>(node)) {
    return [];
  }
  return [node, ...hostElements(node.props.children)];
}

describe("the closed project filter", () => {
  it("is one button reading Project and All projects, its list region hidden and empty", () => {
    const html = card();
    const button = toggle(html);
    expect(button).toContain('aria-expanded="false"');
    expect(button).toContain('aria-controls="list"');
    expect(button).toContain("min-h-13");
    expect(button).toContain(">Project</span>");
    expect(button).toContain(">All projects</span>");
    expect(button).not.toContain("rotate-180");
    expect(html).toContain('<div id="list" hidden=""');
    expect(html).not.toContain('role="radio"');
  });

  it("reads the chosen project's name", () => {
    const html = card({ known: PROJECTS[1] });
    expect(toggle(html)).toContain(">bravo</span>");
    expect(toggle(html)).not.toContain("All projects");
  });
});

describe("the open project filter", () => {
  it("lists the radios under a rule, the chosen one filled, with the chevron turned up", () => {
    const html = card({ open: true, known: PROJECTS[4] });
    expect(toggle(html)).toContain('aria-expanded="true"');
    expect(toggle(html)).toContain("rotate-180");
    expect(html).toContain('<div id="list" class="border-t border-hair pb-1.25">');
    expect(html.match(/role="radio"/g)).toHaveLength(5);
    expect(html.match(/aria-checked="true"/g)).toHaveLength(1);
    expect(html).toContain("Show all 5 projects");
  });

  it("closes when a row is chosen, and hands the choice on", () => {
    const log: string[] = [];
    const tree = ProjectFilterDisclosureCard(
      cardProps({
        open: true,
        onClose: () => log.push("close"),
        onChoose: (repository) => log.push(`choose ${repository}`),
      }),
    );
    const rows = hostElements(tree).find((element) => element.type === ProjectFilterRows);
    const choose = rows?.props.onChoose;
    if (typeof choose !== "function") {
      throw new Error("the open card hands its rows no choice handler");
    }
    choose("alvintoh/delta");
    expect(log).toEqual(["close", "choose alvintoh/delta"]);
  });
});
