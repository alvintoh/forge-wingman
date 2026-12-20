import type { Read } from "./use-read";

/** scopedUrl is path for every project, or path narrowed to one repository by its repo parameter. */
export function scopedUrl(path: string, project: string | null): string {
  return project === null ? path : `${path}?${new URLSearchParams({ repo: project }).toString()}`;
}

/**
 * readFor is the read as the url asked for shows it: an answer or failure for another url, the last
 * project's, is still loading, so a card never draws one project's figures under another's name.
 */
export function readFor<T>(read: Read<T>, url: string): Read<T> {
  return read.status === "loading" || read.url === url ? read : { status: "loading" };
}
