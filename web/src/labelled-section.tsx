import type { ReactNode } from "react";
import { captionClass } from "./caption";

/**
 * LabelledSection is a run of cards under a label on the page's ground: "all projects" over the cards
 * a chosen project cannot narrow.
 */
export function LabelledSection({
  id,
  label,
  children,
}: {
  id: string;
  label: string;
  children: ReactNode;
}) {
  return (
    <section aria-labelledby={id} className="flex min-w-0 flex-col gap-y-2 @[51.25rem]:gap-y-4">
      <h2
        id={id}
        title={label}
        className={`${captionClass} min-w-0 truncate px-padx pt-2 text-ink2`}
      >
        {label}
      </h2>
      {children}
    </section>
  );
}
