import { useEffect, useRef, type FocusEvent, type RefObject } from "react";
import { PAGER_WIDE_QUERY } from "./page-size";
import { focusOnNarrowMove } from "./pager-focus";
import { pageWindow, type PageWindow } from "./page-window";
import { useMedia } from "./use-media";

type PagerProps = {
  // What the range counts, as the page names it: "PRs" gives "PRs 1-10 of 34".
  noun: string;
  // The nav's accessible name, defaulting to "<noun> pages".
  label?: string;
  total: number;
  // The page on screen, counted from 0.
  page: number;
  pageSize: number;
  onPage: (page: number) => void;
  // Whether the range line announces a page change; where a table has two pagers, one does.
  announce?: boolean;
};

type PagerViewProps = {
  noun: string;
  label?: string;
  total: number;
  onPage: (page: number) => void;
  announce?: boolean;
  range: PageWindow;
  wide: boolean;
  previous: RefObject<HTMLButtonElement | null>;
  next: RefObject<HTMLButtonElement | null>;
  onNumbersFocus: () => void;
  onNumbersBlur: (event: FocusEvent<HTMLDivElement>) => void;
};

type PageSlot = number | "gap";

const ELLIPSIS = "gap";

// pageSlots is the page numbers a pager draws, counted from 0, with an ellipsis where pages are
// skipped: every page up to seven, else seven slots keeping the first and last page.
function pageSlots(page: number, last: number): PageSlot[] {
  const total = last + 1;
  const current = page + 1;
  if (total <= 7) {
    return Array.from({ length: total }, (_, index) => index);
  }
  if (current <= 4) {
    return [0, 1, 2, 3, 4, ELLIPSIS, last];
  }
  if (current >= total - 3) {
    return [0, ELLIPSIS, last - 4, last - 3, last - 2, last - 1, last];
  }
  return [0, ELLIPSIS, page - 1, page, page + 1, ELLIPSIS, last];
}

const ROUND_BUTTON =
  "inline-flex size-11 shrink-0 cursor-pointer items-center justify-center rounded-full border border-ink2 bg-card text-ink transition-colors duration-150 hover:bg-track aria-disabled:cursor-not-allowed aria-disabled:border-hair aria-disabled:bg-track aria-disabled:text-muted";

const PAGE_SLOT =
  "inline-flex size-11 shrink-0 items-center justify-center rounded-full text-label";

// Chevron is the arrow inside a pager's round button, pointing the way the page moves.
function Chevron({ direction }: { direction: "previous" | "next" }) {
  return (
    <svg
      aria-hidden="true"
      width="8"
      height="14"
      viewBox="0 0 8 14"
      className="shrink-0 overflow-visible"
    >
      <path
        d={direction === "previous" ? "M7 1L1 7l6 6" : "M1 1l6 6l-6 6"}
        fill="none"
        stroke="currentColor"
        strokeWidth="1.6"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/**
 * Pager moves a paged table between its pages: the range of rows on screen and the chevron buttons
 * with the page numbers beside them from 768px, or one row of Previous, "Page 2 of 4" and Next
 * below it. The range line is a polite live region, and a press that disables its own chevron
 * moves focus to the other. It draws nothing when every row fits on one page.
 */
export function Pager({ noun, label, total, page, pageSize, onPage, announce = true }: PagerProps) {
  const range = pageWindow(total, page, pageSize);
  const wide = useMedia(PAGER_WIDE_QUERY);
  const previous = useRef<HTMLButtonElement>(null);
  const next = useRef<HTMLButtonElement>(null);
  const numbersFocused = useRef(false);
  const wasWide = useRef(wide);
  useEffect(() => {
    if (focusOnNarrowMove(wasWide.current, wide, numbersFocused.current, range, previous, next)) {
      numbersFocused.current = false;
    }
    wasWide.current = wide;
  }, [wide, range.previous, range.next]);
  return (
    <PagerView
      noun={noun}
      label={label}
      total={total}
      onPage={onPage}
      announce={announce}
      range={range}
      wide={wide}
      previous={previous}
      next={next}
      onNumbersFocus={() => {
        numbersFocused.current = true;
      }}
      onNumbersBlur={(event) => {
        const container = event.currentTarget;
        const next = event.relatedTarget as Node | null;
        if (next !== null) {
          if (!container.contains(next)) {
            numbersFocused.current = false;
          }
          return;
        }
        setTimeout(() => {
          if (container.isConnected) {
            numbersFocused.current = false;
          }
        }, 0);
      }}
    />
  );
}

/** PagerView draws the pager for a given range and width, without reading media or holding hooks. */
export function PagerView({
  noun,
  label,
  total,
  onPage,
  announce = true,
  range,
  wide,
  previous,
  next,
  onNumbersFocus,
  onNumbersBlur,
}: PagerViewProps) {
  if (!range.paged) {
    return null;
  }
  const pages = range.last + 1;
  const rangeLine = (
    <p role={announce ? "status" : undefined} className="text-label text-ink2">
      {noun} {range.from}-{range.to} of {total}
    </p>
  );
  const previousButton = (
    <button
      ref={previous}
      type="button"
      aria-disabled={range.previous ? undefined : true}
      onClick={() => {
        if (!range.previous) {
          return;
        }
        onPage(range.page - 1);
        if (range.page === 1) {
          next.current?.focus();
        }
      }}
      className={ROUND_BUTTON}
    >
      <Chevron direction="previous" />
      <span className="sr-only">Previous page</span>
    </button>
  );
  const nextButton = (
    <button
      ref={next}
      type="button"
      aria-disabled={range.next ? undefined : true}
      onClick={() => {
        if (!range.next) {
          return;
        }
        onPage(range.page + 1);
        if (range.page === range.last - 1) {
          previous.current?.focus();
        }
      }}
      className={ROUND_BUTTON}
    >
      <Chevron direction="next" />
      <span className="sr-only">Next page</span>
    </button>
  );
  if (!wide) {
    return (
      <nav aria-label={label ?? `${noun} pages`} className="flex flex-col gap-y-2">
        {rangeLine}
        <div className="flex items-center justify-between gap-x-4">
          {previousButton}
          <p className="text-label font-semibold text-ink">
            Page {range.page + 1} of {pages}
          </p>
          {nextButton}
        </div>
      </nav>
    );
  }
  return (
    <nav
      aria-label={label ?? `${noun} pages`}
      className="flex items-center justify-between gap-x-4"
    >
      {rangeLine}
      <div className="flex items-center gap-2">
        {previousButton}
        <div className="flex items-center gap-1" onFocus={onNumbersFocus} onBlur={onNumbersBlur}>
          {pageSlots(range.page, range.last).map((slot, index) =>
            slot === ELLIPSIS ? (
              <span key={`gap-${index}`} aria-hidden="true" className={`${PAGE_SLOT} text-muted`}>
                …
              </span>
            ) : (
              <button
                key={slot}
                type="button"
                aria-label={`Page ${slot + 1}`}
                aria-current={slot === range.page ? "page" : undefined}
                onClick={() => onPage(slot)}
                className={`${PAGE_SLOT} cursor-pointer transition-colors duration-150 ${
                  slot === range.page
                    ? "bg-accent font-semibold text-card"
                    : "text-ink hover:bg-track"
                }`}
              >
                {slot + 1}
              </button>
            ),
          )}
        </div>
        {nextButton}
      </div>
    </nav>
  );
}
