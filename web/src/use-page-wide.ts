import { useLayoutEffect, useRef, useState } from "react";

// The page's split in rem: the width of the `@[51.25rem]` container query the pages lay out by, which
// a class name cannot import, so the two are kept equal by hand.
const PAGE_SPLIT_REM = 51.25;

/** isPageWide is whether a page container `width` px wide is at least the split, at this root font size. */
export function isPageWide(width: number, rootFontPx: number): boolean {
  return width >= PAGE_SPLIT_REM * rootFontPx;
}

/**
 * usePageWide says whether the page container, the `main` holding the element its ref is on, is at
 * least the split width: measured before the first paint, and again as it resizes. It is true until
 * measured, as a server draws the desktop, and stays true outside a page container.
 */
export function usePageWide<T extends HTMLElement>() {
  const ref = useRef<T>(null);
  const [wide, setWide] = useState(true);

  useLayoutEffect(() => {
    const page = ref.current?.closest("main");
    if (!page) {
      return;
    }
    const measure = () =>
      setWide(
        isPageWide(
          page.clientWidth,
          Number.parseFloat(getComputedStyle(document.documentElement).fontSize),
        ),
      );
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(page);
    return () => observer.disconnect();
  }, []);

  return { ref, wide };
}
