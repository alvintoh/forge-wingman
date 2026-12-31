import type { Read } from "../stats/use-read";
import { type GitHubMinutes, PAUSE_WHY, pauseWords } from "./minutes";

/**
 * GitHubMinutesNote is the Running now card's first row during a pause of private builds: until when, and
 * why. It shows nothing while loading, on a failed read, or when no pause holds, and its status region
 * stays, so a pause that starts while the page is open is heard.
 */
export function GitHubMinutesNote({ read }: { read: Read<GitHubMinutes> }) {
  const pauses = read.status === "ready" ? read.body.pauses : [];
  if (pauses.length === 0) {
    return <div role="status" />;
  }
  return (
    <div role="status" className="border-b border-hair py-3">
      {pauses.map((pause) => (
        <p
          key={pause.account}
          className="text-cap leading-4 font-semibold wrap-break-word text-defer"
        >
          {pauseWords(pause, pauses.length > 1)}
        </p>
      ))}
      <p className="mt-0.5 text-cap leading-4 text-muted">{PAUSE_WHY}</p>
    </div>
  );
}
