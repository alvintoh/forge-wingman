import { useState } from "react";

/**
 * useOpenWhile holds whether Details is open. It shuts when Details stops being offered, so Details
 * offered again starts shut.
 */
export function useOpenWhile(offered: boolean, initially: boolean) {
  const [open, setOpen] = useState(initially);
  if (open && !offered) {
    setOpen(false);
  }
  return [open && offered, setOpen] as const;
}
