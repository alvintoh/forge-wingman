import type { RefObject } from "react";
import type { PageWindow } from "./page-window";

/**
 * focusOnNarrowMove moves focus to an enabled chevron when the pager narrows while a page-number
 * button held focus, and says whether it moved it.
 */
export function focusOnNarrowMove(
  wasWide: boolean,
  wide: boolean,
  numbersFocused: boolean,
  range: PageWindow,
  previous: RefObject<HTMLButtonElement | null>,
  next: RefObject<HTMLButtonElement | null>,
): boolean {
  if (!wasWide || wide || !numbersFocused) {
    return false;
  }
  (range.previous ? previous : next).current?.focus();
  return true;
}
