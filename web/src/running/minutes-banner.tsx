import type { Read } from "../stats/use-read";
import { type GitHubMinutes, pauseWords } from "./minutes";

/**
 * GitHubMinutesBanner shows each active account's pause on private builds: why
 * it is paused and when the pause ends. It draws nothing while loading, on a
 * failed read, or when no pause holds.
 */
export function GitHubMinutesBanner({ read }: { read: Read<GitHubMinutes> }) {
  if (read.status !== "ready" || read.body.pauses.length === 0) {
    return null;
  }
  return (
    <section aria-label="GitHub Actions minutes" className="mt-4 px-padx lg:pl-4">
      <div role="status" className="card-frame px-4 py-3 text-body leading-relaxed text-ink">
        {read.body.pauses.map((pause) => (
          <p key={`${pause.account} ${pause.until}`}>{pauseWords(pause)}</p>
        ))}
      </div>
    </section>
  );
}
