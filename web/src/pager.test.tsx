import { describe, expect, it } from "bun:test";
import type { ReactElement, ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { elementsOf, press } from "./element-tree";
import { PAGER_BREAKPOINT, PAGER_WIDE_QUERY } from "./page-size";
import { PagerView } from "./pager";
import { focusOnNarrowMove } from "./pager-focus";
import { pageWindow } from "./page-window";

type DrawOptions = {
  total?: number;
  page?: number;
  pageSize?: number;
  announce?: boolean;
  wide?: boolean;
};

function draw({
  total = 40,
  page = 0,
  pageSize = 10,
  announce = true,
  wide = false,
}: DrawOptions = {}) {
  return renderToStaticMarkup(
    <PagerView
      noun="PRs"
      total={total}
      onPage={() => {}}
      announce={announce}
      range={pageWindow(total, page, pageSize)}
      wide={wide}
      previous={{ current: null }}
      next={{ current: null }}
      onNumbersFocus={() => {}}
      onNumbersBlur={() => {}}
    />,
  );
}

type InteractiveOptions = DrawOptions & {
  onPage?: (page: number) => void;
  previous?: { current: HTMLButtonElement | null };
  next?: { current: HTMLButtonElement | null };
};

function interactive({
  total = 40,
  page = 0,
  pageSize = 10,
  announce = true,
  wide = true,
  onPage = () => {},
  previous = { current: null },
  next = { current: null },
}: InteractiveOptions = {}) {
  return elementsOf(
    <PagerView
      noun="PRs"
      total={total}
      onPage={onPage}
      announce={announce}
      range={pageWindow(total, page, pageSize)}
      wide={wide}
      previous={previous}
      next={next}
      onNumbersFocus={() => {}}
      onNumbersBlur={() => {}}
    />,
  );
}

type Element = ReactElement<Record<string, unknown>>;

function controlNamed(elements: Element[], name: string): Element {
  const found = elements.find((element) => {
    if (element.type !== "button") {
      return false;
    }
    if (element.props["aria-label"] === name) {
      return true;
    }
    return elementsOf(element.props.children as ReactNode).some(
      (child) => child.props.children === name,
    );
  });
  if (found === undefined) {
    throw new Error(`no ${name} button`);
  }
  return found;
}

function slots(html: string): string[] {
  const list = /<div class="flex items-center gap-1">(.*?)<\/div>/s.exec(html)?.[1] ?? "";
  return [...list.matchAll(/<button[^>]*>(\d+)<\/button>|<span[^>]*>…<\/span>/g)].map(
    (match) => match[1] ?? "…",
  );
}

function chevronTag(html: string, name: string): string {
  const pattern = new RegExp(`<button[^>]*>(?:(?!</button>).)*?<span[^>]*>${name}</span>`, "s");
  return pattern.exec(html)?.[0] ?? "";
}

describe("the pager breakpoint", () => {
  it("breaks where the rows per page break, at (min-width: 768px)", () => {
    expect(PAGER_BREAKPOINT).toBe(768);
    expect(PAGER_WIDE_QUERY).toBe("(min-width: 768px)");
  });
});

describe("Pager from 768px", () => {
  it("puts the range line left, then Previous page, the page numbers and Next page on one line", () => {
    const html = draw({ wide: true, total: 40, page: 1, pageSize: 10 });
    expect(html).toContain('class="flex items-center justify-between gap-x-4"');
    expect(html.match(/Previous page/g)).toHaveLength(1);
    expect(html.match(/Next page/g)).toHaveLength(1);
    const range = html.indexOf("PRs 11-20 of 40");
    const previous = html.indexOf("Previous page");
    const pages = html.indexOf('aria-label="Page 1"');
    const next = html.indexOf("Next page");
    expect(range).toBeLessThan(previous);
    expect(previous).toBeLessThan(pages);
    expect(pages).toBeLessThan(next);
    for (const name of ["Previous page", "Next page"]) {
      const tag = chevronTag(html, name);
      expect(tag).toContain("size-11");
      expect(tag).toContain("rounded-full");
      expect(tag).not.toContain("aria-label");
    }
  });

  const cases: [string, number, number, string[]][] = [
    ["lists every page when there are seven or fewer", 70, 0, ["1", "2", "3", "4", "5", "6", "7"]],
    [
      "lists the first five and the last page on page four of eight",
      80,
      3,
      ["1", "2", "3", "4", "5", "…", "8"],
    ],
    [
      "lists the first page, an ellipsis and the last five on page five of eight",
      80,
      4,
      ["1", "…", "4", "5", "6", "7", "8"],
    ],
    [
      "lists the first five and the last page early in twelve",
      120,
      0,
      ["1", "2", "3", "4", "5", "…", "12"],
    ],
    [
      "lists one page either side of the current page in the middle of twelve",
      120,
      4,
      ["1", "…", "4", "5", "6", "…", "12"],
    ],
    [
      "keeps page eight of twelve in the middle window",
      120,
      7,
      ["1", "…", "7", "8", "9", "…", "12"],
    ],
    ["mirrors the start on page nine of twelve", 120, 8, ["1", "…", "8", "9", "10", "11", "12"]],
    [
      "mirrors the start on the last page of twelve",
      120,
      11,
      ["1", "…", "8", "9", "10", "11", "12"],
    ],
  ];

  for (const [name, total, page, expected] of cases) {
    it(name, () => {
      expect(slots(draw({ wide: true, total, page, pageSize: 10 }))).toEqual(expected);
    });
  }

  it("fills the clamped current page's number with the accent and marks it aria-current", () => {
    const html = draw({ wide: true, total: 40, page: 99, pageSize: 10 });
    const current = /<button[^>]*aria-label="Page 4"[^>]*>/.exec(html)?.[0] ?? "";
    expect(current).toContain('aria-current="page"');
    expect(current).toContain("bg-accent");
    expect(html.match(/aria-current="page"/g)).toHaveLength(1);
  });

  it("marks a chevron with nowhere to go aria-disabled while keeping its 44px button", () => {
    const first = draw({ wide: true, total: 40, page: 0, pageSize: 10 });
    expect(chevronTag(first, "Previous page")).toContain('aria-disabled="true"');
    expect(chevronTag(first, "Previous page")).toContain("size-11");
    expect(chevronTag(first, "Next page")).not.toContain('aria-disabled="true"');
    const last = draw({ wide: true, total: 40, page: 3, pageSize: 10 });
    expect(chevronTag(last, "Next page")).toContain('aria-disabled="true"');
    expect(chevronTag(last, "Next page")).toContain("size-11");
  });
});

describe("Pager under 768px", () => {
  it("draws the range line over one row of Previous, Page 2 of 4 and Next", () => {
    const html = draw({ total: 40, page: 1, pageSize: 10 });
    expect(html).toContain('class="flex flex-col gap-y-2"');
    expect(html).toContain("PRs 11-20 of 40");
    expect(html).toContain("Page 2 of 4");
    expect(html).not.toContain('aria-label="Page 2"');
    expect(html).not.toContain("bg-accent");
    const range = html.indexOf("PRs 11-20 of 40");
    const previous = html.indexOf("Previous page");
    const text = html.indexOf("Page 2 of 4");
    const next = html.indexOf("Next page");
    expect(range).toBeLessThan(previous);
    expect(previous).toBeLessThan(text);
    expect(text).toBeLessThan(next);
  });

  it("names the clamped current page in the compact text", () => {
    expect(draw({ total: 40, page: 99, pageSize: 10 })).toContain("Page 4 of 4");
  });

  it("gives only the announcing pager a status region", () => {
    expect(draw({ announce: true })).toContain('role="status"');
    expect(draw({ announce: false })).not.toContain('role="status"');
  });

  it("draws no pager when every row fits on one page", () => {
    expect(draw({ total: 10, page: 0, pageSize: 10 })).toBe("");
  });
});

describe("narrowing with a page number focused", () => {
  it("moves focus to Previous when it is enabled", () => {
    const focused: string[] = [];
    const previous = {
      current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
    };
    const next = {
      current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
    };
    const moved = focusOnNarrowMove(true, false, true, pageWindow(40, 1, 10), previous, next);
    expect(moved).toBe(true);
    expect(focused).toEqual(["previous"]);
  });

  it("moves focus to Next when Previous is disabled at the first page", () => {
    const focused: string[] = [];
    const previous = {
      current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
    };
    const next = {
      current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
    };
    const moved = focusOnNarrowMove(true, false, true, pageWindow(40, 0, 10), previous, next);
    expect(moved).toBe(true);
    expect(focused).toEqual(["next"]);
  });

  it("leaves focus alone when a page number was not focused or the pager stays wide", () => {
    const focused: string[] = [];
    const previous = {
      current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
    };
    const next = {
      current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
    };
    const range = pageWindow(40, 1, 10);
    expect(focusOnNarrowMove(true, false, false, range, previous, next)).toBe(false);
    expect(focusOnNarrowMove(false, false, true, range, previous, next)).toBe(false);
    expect(focusOnNarrowMove(true, true, true, range, previous, next)).toBe(false);
    expect(focused).toEqual([]);
  });
});

describe("Pager interactions", () => {
  it("ignores a press on Previous when there is no previous page", () => {
    const calls: number[] = [];
    const buttons = interactive({
      total: 40,
      page: 0,
      wide: true,
      onPage: (next) => calls.push(next),
    });
    const previous = controlNamed(buttons, "Previous page");
    expect(previous.props["aria-disabled"]).toBe(true);
    press(previous, "onClick");
    expect(calls).toEqual([]);
  });

  it("ignores a press on Next when there is no next page", () => {
    const calls: number[] = [];
    const buttons = interactive({
      total: 40,
      page: 3,
      wide: true,
      onPage: (next) => calls.push(next),
    });
    const next = controlNamed(buttons, "Next page");
    expect(next.props["aria-disabled"]).toBe(true);
    press(next, "onClick");
    expect(calls).toEqual([]);
  });

  it("moves to the next page and focuses Previous when Next disables itself", () => {
    const calls: number[] = [];
    const focused: string[] = [];
    const previous = {
      current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
    };
    const next = {
      current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
    };
    const buttons = interactive({
      total: 30,
      page: 1,
      pageSize: 10,
      wide: true,
      previous,
      next,
      onPage: (nextPage) => calls.push(nextPage),
    });
    press(controlNamed(buttons, "Next page"), "onClick");
    expect(calls).toEqual([2]);
    expect(focused).toEqual(["previous"]);
  });

  it("moves to the previous page and focuses Next when Previous disables itself", () => {
    const calls: number[] = [];
    const focused: string[] = [];
    const previous = {
      current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
    };
    const next = {
      current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
    };
    const buttons = interactive({
      total: 20,
      page: 1,
      pageSize: 10,
      wide: true,
      previous,
      next,
      onPage: (nextPage) => calls.push(nextPage),
    });
    press(controlNamed(buttons, "Previous page"), "onClick");
    expect(calls).toEqual([0]);
    expect(focused).toEqual(["next"]);
  });

  it("leaves focus on Next when another next page remains", () => {
    const calls: number[] = [];
    const focused: string[] = [];
    const buttons = interactive({
      total: 40,
      page: 0,
      wide: true,
      previous: {
        current: { focus: () => focused.push("previous") } as unknown as HTMLButtonElement,
      },
      next: {
        current: { focus: () => focused.push("next") } as unknown as HTMLButtonElement,
      },
      onPage: (nextPage) => calls.push(nextPage),
    });
    press(controlNamed(buttons, "Next page"), "onClick");
    expect(calls).toEqual([1]);
    expect(focused).toEqual([]);
  });

  it("goes to the page number pressed", () => {
    const calls: number[] = [];
    const buttons = interactive({
      total: 40,
      page: 0,
      wide: true,
      onPage: (nextPage) => calls.push(nextPage),
    });
    press(controlNamed(buttons, "Page 3"), "onClick");
    expect(calls).toEqual([2]);
  });

  it("moves by the chevrons in the compact pager too", () => {
    const calls: number[] = [];
    const buttons = interactive({
      total: 40,
      page: 1,
      wide: false,
      onPage: (nextPage) => calls.push(nextPage),
    });
    press(controlNamed(buttons, "Next page"), "onClick");
    press(controlNamed(buttons, "Previous page"), "onClick");
    expect(calls).toEqual([2, 0]);
  });
});
