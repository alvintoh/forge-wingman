type CloseButtonProps = Omit<React.ComponentProps<"button">, "type" | "children">;

/**
 * CloseButton is a modal's round dismiss: an 11px cross inside a visible 44px circle on the page
 * ground, named Close. The caller places it.
 */
export function CloseButton({ className = "", ...rest }: CloseButtonProps) {
  return (
    <button
      type="button"
      aria-label="Close"
      {...rest}
      className={`flex size-11 cursor-pointer items-center justify-center rounded-full border border-hair bg-ground text-ink2 transition-colors duration-150 hover:bg-track ${className}`}
    >
      <svg
        aria-hidden="true"
        width="11"
        height="11"
        viewBox="0 0 11 11"
        className="overflow-visible"
      >
        <path
          d="M0 0l11 11M11 0l-11 11"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.8"
          strokeLinecap="round"
        />
      </svg>
    </button>
  );
}
