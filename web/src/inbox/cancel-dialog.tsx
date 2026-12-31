import { RemoveConfirm } from "../confirm-dialog";
import { type Opened, listDialog } from "./keyboard";
import { type InboxRun, parsePull } from "./run";

const WITH_PR_WORDS = "It leaves this list. Its pull request stays open on GitHub, unchanged.";
const WITHOUT_PR_WORDS = "It leaves this list. Nothing else changes.";

type DialogProps = {
  opened: Opened | null;
  onClose: () => void;
  onConfirm: (run: InboxRun) => void;
};

// CancelDialog confirms taking one run off the inbox. It opens when `opened` is set, and REMOVE hands
// the run to onConfirm.
export function CancelDialog({ opened, onClose, onConfirm }: DialogProps) {
  const run = opened?.run;
  return (
    <RemoveConfirm
      opening={opened}
      title="Remove this run?"
      who={`${run?.repo} · ${run?.ticket}`}
      words={parsePull(run?.pr_url ?? "") === null ? WITHOUT_PR_WORDS : WITH_PR_WORDS}
      onClose={onClose}
      onConfirm={() => run !== undefined && onConfirm(run)}
      marks={listDialog}
    />
  );
}
