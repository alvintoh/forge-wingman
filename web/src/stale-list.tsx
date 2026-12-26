/** StaleListLine says a list on screen is the last read, because reading it again failed. */
export function StaleListLine({ className }: { className: string }) {
  return (
    <p role="status" className={`${className} text-cap text-defer`.trimStart()}>
      The list could not be refreshed; showing the last read.
    </p>
  );
}
