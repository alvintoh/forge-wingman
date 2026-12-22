import { describe, expect, it, mock } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { elementsOf, press } from "../element-tree";
import { ModelSelect } from "./model-select";

const OPTIONS = ["deepseek-v4.1-flash", "muse-spark-1.3", "glm-5.3"];

function select(over: Partial<Parameters<typeof ModelSelect>[0]> = {}) {
  return (
    <ModelSelect
      phase="plan"
      model="muse-spark-1.3"
      options={OPTIONS}
      markers={{}}
      open={false}
      active={0}
      disabled={false}
      stale={false}
      onToggle={() => {}}
      onKey={() => false}
      onChoose={() => {}}
      {...over}
    />
  );
}

function find(node: React.ReactNode, predicate: (props: Record<string, unknown>) => boolean) {
  const element = elementsOf(node).find((candidate) => predicate(candidate.props));
  if (element === undefined) {
    throw new Error("not drawn");
  }
  return element;
}

describe("a model select, shut", () => {
  const html = renderToStaticMarkup(select());

  it("is a combobox named for its phase, holding the model's full name", () => {
    expect(html).toMatch(/role="combobox"[^>]*aria-label="Plan model"/);
    expect(html).toContain('aria-haspopup="listbox"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toMatch(/<span class="min-w-0 truncate">Muse Spark 1\.3<\/span><svg/);
    expect(html).toContain('aria-controls="config-model-plan-list"');
    expect(html).toContain('id="config-model-plan-list"');
  });

  it("draws no active outline on an option while shut, whichever the arrows were last on", () => {
    expect(html).not.toContain("outline-accent");
    expect(
      renderToStaticMarkup(select({ open: true, active: 1 })).match(/outline-accent/g),
    ).toHaveLength(1);
  });

  it("is 28px tall in a 44px target, its outline drawn inside so no border shrinks the target", () => {
    expect(html).toMatch(/<button[^>]*class="[^"]*\bh-7\b[^"]*before:-inset-y-2/);
    expect(html).toMatch(/<button[^>]*class="[^"]*\bring-1\b[^"]*\bring-inset\b/);
    expect(html).not.toMatch(/<button[^>]*class="[^"]*\bborder\b/);
  });

  it("draws its chevron in the second ink and its text 10px from the edge", () => {
    expect(html).toMatch(/<svg[^>]*class="shrink-0 text-ink2"/);
    expect(html).toMatch(/<button[^>]*class="[^"]*\bpl-2\.5\b/);
  });

  it("hides its list and names no active option", () => {
    expect(html).toMatch(/<ul[^>]*role="listbox"[^>]*hidden=""/);
    expect(html).not.toContain("aria-activedescendant");
  });
});

describe("a model select, open", () => {
  it("sets the tick 16px and the name 34px from the list's edge", () => {
    const open = renderToStaticMarkup(select({ open: true }));
    expect(open).toMatch(/<ul[^>]*class="[^"]*\bp-1\b/);
    expect(open).toMatch(/<li[^>]*class="[^"]*\bgap-2\.5\b[^"]*\bpx-3\b/);
  });

  const html = renderToStaticMarkup(select({ open: true, active: 2 }));

  it("lists one 44px option per model with the chosen one selected and ticked", () => {
    expect(html.match(/role="option"/g)).toHaveLength(3);
    expect(html.match(/<li[^>]*class="[^"]*\bh-11\b/g)).toHaveLength(3);
    expect(html.match(/aria-selected="true"/g)).toHaveLength(1);
    expect(html).toMatch(/aria-selected="true"[^>]*><span[^>]*><svg/);
  });

  it("is expanded and names the active option", () => {
    expect(html).toContain('aria-expanded="true"');
    expect(html).toContain('aria-activedescendant="config-model-plan-2"');
    expect(html).toMatch(/id="config-model-plan-2"/);
  });
});

describe("a model select whose stored model is no longer offered", () => {
  it("still shows that model and ticks no option", () => {
    const html = renderToStaticMarkup(select({ model: "retired-model", open: true }));
    expect(html).toContain("Retired Model");
    expect(html).not.toContain('aria-selected="true"');
  });
});

describe("an inactive model select", () => {
  it("disables the combobox", () => {
    expect(renderToStaticMarkup(select({ disabled: true, model: null }))).toMatch(
      /<button[^>]*disabled=""/,
    );
    expect(renderToStaticMarkup(select())).not.toMatch(/<button[^>]*disabled=""/);
  });
});

describe("its handlers", () => {
  it("toggles on a press of the combobox, naming its phase", () => {
    const onToggle = mock((_phase: string) => {});
    press(
      find(select({ onToggle }), (p) => p.role === "combobox"),
      "onClick",
    );
    expect(onToggle).toHaveBeenCalledWith("plan");
  });

  it("keeps the page from acting on a key the list used, and only then", () => {
    const keys: string[] = [];
    const onKey = (_phase: string, key: string) => {
      keys.push(key);
      return key === "ArrowDown";
    };
    const combobox = find(select({ onKey }), (p) => p.role === "combobox");
    const prevented: string[] = [];
    for (const key of ["ArrowDown", "a"]) {
      press(combobox, "onKeyDown", { key, preventDefault: () => prevented.push(key) });
    }
    expect(keys).toEqual(["ArrowDown", "a"]);
    expect(prevented).toEqual(["ArrowDown"]);
  });

  it("chooses the option pressed, and keeps a press from taking focus off the combobox", () => {
    const onChoose = mock((_phase: string, _model: string) => {});
    const option = find(select({ onChoose, open: true }), (p) => p["data-model"] === "glm-5.3");
    press(option, "onClick", { currentTarget: { dataset: { model: "glm-5.3" } } });
    expect(onChoose).toHaveBeenCalledWith("plan", "glm-5.3");
    let prevented = false;
    press(option, "onMouseDown", { preventDefault: () => (prevented = true) });
    expect(prevented).toBe(true);
  });
});

describe("a model select with a stale model", () => {
  const html = renderToStaticMarkup(
    select({ model: "retired-model", stale: true, open: true, active: -1 }),
  );

  it("says aloud that the model is no longer offered, and draws no tick or active option", () => {
    expect(html).toMatch(/aria-describedby="config-model-plan-stale"/);
    expect(html).toMatch(
      /<span id="config-model-plan-stale" class="sr-only">No longer offered<\/span>/,
    );
    expect(html).not.toContain("aria-activedescendant");
    expect(html).not.toContain('aria-selected="true"');
  });

  it("says nothing of it for a model that is offered", () => {
    expect(renderToStaticMarkup(select())).not.toContain("No longer offered");
  });

  it("ticks nothing even where the model is a listed option", () => {
    expect(renderToStaticMarkup(select({ stale: true, open: true }))).not.toContain(
      'aria-selected="true"',
    );
  });
});

describe("a model select with no options", () => {
  it("is aria-disabled, and one with options is not", () => {
    expect(renderToStaticMarkup(select({ options: [] }))).toContain('aria-disabled="true"');
    expect(renderToStaticMarkup(select())).toContain('aria-disabled="false"');
  });
});

describe("a long list", () => {
  it("is capped at exactly six 44px rows and its padding, with no border to clip the sixth, and scrolls", () => {
    expect(renderToStaticMarkup(select({ open: true }))).toMatch(
      /<ul[^>]*class="[^"]*\bmax-h-68\b[^"]*\boverflow-y-auto\b/,
    );
    expect(renderToStaticMarkup(select({ open: true }))).not.toMatch(
      /<ul[^>]*class="[^"]*\bborder\b/,
    );
  });
});

describe("a model select's marks", () => {
  const marked = { "muse-spark-1.3": "new", "glm-5.3": "price_changed" };

  function pills(html: string): string[] {
    return [...html.matchAll(/<span class="ml-2[^"]*">([^<]*)<\/span>/g)].map(([, text]) => text);
  }

  it("draws the pill of each marked model in an open list, and none for an unmarked one", () => {
    const html = renderToStaticMarkup(select({ open: true, markers: marked }));
    expect(pills(html)).toEqual(["New", "Price changed"]);
    expect(html).toMatch(/data-model="muse-spark-1\.3"[^>]*>.*?New<\/span><\/li>/);
  });

  it("finds a mark by the whole id the settings response names, provider included", () => {
    const html = renderToStaticMarkup(
      select({
        open: true,
        markers: { "opencode-go/glm-5.3": "new" },
        options: ["opencode-go/glm-5.3", "opencode-go/muse-spark-1.3"],
      }),
    );
    expect(pills(html)).toEqual(["New"]);
  });

  it("keeps the pills inside the list, which is hidden while shut, and out of the combobox", () => {
    const html = renderToStaticMarkup(select({ markers: marked }));
    expect(html).toMatch(/<ul[^>]*hidden=""/);
    expect(html.slice(0, html.indexOf("<ul"))).not.toMatch(/New|Price changed/);
    expect(html.slice(html.indexOf("<ul"))).toContain("Price changed");
  });

  it("draws no pill for a mark it does not know, or a model id that is an Object property", () => {
    const html = renderToStaticMarkup(
      select({
        open: true,
        markers: { "glm-5.3": "retired" },
        options: ["constructor", "glm-5.3"],
      }),
    );
    expect(pills(html)).toEqual([]);
  });

  it("draws the pill 20px high, outlined 1px, right of the name with 8px between, in the row's 44px", () => {
    const html = renderToStaticMarkup(select({ open: true, markers: marked }));
    const pill = html.match(/<span class="(ml-2[^"]*)">New/)?.[1] ?? "";
    for (const word of ["ml-2", "h-5", "border", "rounded-full", "shrink-0"]) {
      expect(pill.split(" ")).toContain(word);
    }
    expect(html).toMatch(/<li[^>]*class="[^"]*\bh-11\b[^"]*\bpx-3\b/);
  });

  it("keeps the pill's words in the option's content, which names it, and hides none of them", () => {
    const html = renderToStaticMarkup(select({ open: true, markers: marked }));
    const option = html.match(/<li[^>]*data-model="glm-5\.3"[^>]*>(.*?)<\/li>/)?.[1] ?? "";
    expect(option.replace(/<[^>]*>/g, "")).toBe("GLM 5.3Price changed");
    expect(option).not.toContain('aria-hidden="true">Price');
  });

  it("truncates a long name before the pill and names a model the page has not seen", () => {
    const html = renderToStaticMarkup(
      select({ open: true, markers: { "brand-new-9": "new" }, options: ["brand-new-9"] }),
    );
    expect(html).toMatch(
      /<span class="min-w-0 flex-1 truncate">Brand New 9<\/span><span class="ml-2/,
    );
  });
});
