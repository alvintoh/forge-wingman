import type { Read } from "../stats/use-read";
import { type GitHubMinutes, PAUSE_WHY, pauseWords } from "./minutes";

/**
 * GitHubMinutesNote is the Running now card's first row during a pause of private builds: until when, and
 * why. It draws nothing while loading, on a failed read, or when no pause holds.
 */
export function GitHubMinutesNote({ read }: { read: Read<GitHubMinutes> }) {
  if (read.status !== "ready" || read.body.pauses.length === 0) {
    return null;
  }
  const { pauses } = read.body;
  return (
    <div role="status" className="border-b border-hair py-3">
      {pauses.map((pause) => (
        <p key={pause.account} className="text-cap leading-4 font-semibold text-defer">
          {pauseWords(pause, pauses.length > 1)}
        </p>
      ))}
      <p className="mt-0.5 text-cap leading-4 text-muted">{PAUSE_WHY}</p>
    </div>
  );
}
