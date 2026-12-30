import type { Read } from "../stats/use-read";
import { type GitHubMinutes, pauseWords } from "./minutes";

/**
 * GitHubMinutesBanner shows each account's pause on private builds: why, and when it ends. It
 * draws nothing while loading, on a failed read, or when no pause holds.
 */
export function GitHubMinutesBanner({ read }: { read: Read<GitHubMinutes> }) {
  if (read.status !== "ready" || read.body.pauses.length === 0) {
    return null;
  }
  return (
    <div className="mt-4 px-padx lg:pl-4">
      <div
        role="status"
        className="card-frame flex flex-col gap-2 py-3 text-body leading-5 text-ink max-sm:-mx-2.5"
      >
        {read.body.pauses.map((pause) => (
          <p key={pause.account}>{pauseWords(pause)}</p>
        ))}
      </div>
    </div>
  );
}
