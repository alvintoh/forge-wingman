/**
 * foldWithChosen is the first `count` items of a list, then `chosen`, one of the list's own items,
 * after them when it ranks lower, so a folded list never hides the choice.
 */
export function foldWithChosen<T>(items: readonly T[], count: number, chosen: T | undefined): T[] {
  const first = items.slice(0, count);
  return chosen === undefined || first.includes(chosen) ? first : [...first, chosen];
}
