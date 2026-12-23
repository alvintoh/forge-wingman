import type { ChangeEvent, ReactNode } from "react";

type NativeSelectProps = {
  id: string;
  value: string;
  onChange: (event: ChangeEvent<HTMLSelectElement>) => void;
  className?: string;
  // The face of the value, mono unless the options are words.
  fontClass?: string;
  children: ReactNode;
};

/** NativeSelect draws a native select with the app's 48px control height and chevron. */
export function NativeSelect({
  id,
  value,
  onChange,
  className = "relative",
  fontClass = "font-mono",
  children,
}: NativeSelectProps) {
  return (
    <div className={className}>
      <select
        id={id}
        value={value}
        onChange={onChange}
        className={`block h-12 w-full cursor-pointer appearance-none truncate rounded-tile border border-ink2 bg-ground pr-12 pl-3.5 text-head text-ink ${fontClass}`}
      >
        {children}
      </select>
      <svg
        aria-hidden="true"
        width="10"
        height="5"
        viewBox="0 0 10 5"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.75"
        strokeLinecap="round"
        strokeLinejoin="round"
        className="pointer-events-none absolute top-[21px] right-4 overflow-visible text-ink2"
      >
        <path d="M0 0l5 5l5 -5" />
      </svg>
    </div>
  );
}
