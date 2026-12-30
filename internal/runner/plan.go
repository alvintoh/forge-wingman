package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// planFileListInstruction tells the plan agent the exact format its final
// message must end with, since nothing external defines a plan artifact format.
const planFileListInstruction = "Do not edit any files or run any shell commands: this phase is planning only.\n\n" +
	"End your final response with a fenced code block listing every file you plan to add or change, " +
	"one repository-relative path per line and nothing else in the block. Include the test file " +
	"alongside each source file you expect it to need — if the build edits a file this list does not " +
	"name, its PR body lists those files when the plan is recorded or carried in its summary:\n\n" +
	"```plan-files\npath/one.go\npath/one_test.go\npath/two.go\n```"

// planDecisionInstruction is appended to the plan-files instruction for a guided
// plan: the phase that may ask the owner a decision it may not take alone, and
// how to phrase the request. The file list stays the default ending; the
// decision block replaces it only when the plan genuinely needs the owner. Its
// bounds are formatted from the constants decision.go's re-check reads, so the
// prompt states the limits the check enforces.
func planDecisionInstruction() string {
	return "But if — and only if — you need a decision you may not take alone, end your final response " +
		"with a fenced decision block instead of the file list. A decision is yours to ask only when it is outward-facing " +
		"(it reaches a third party), irreversible (it cannot be undone), a security choice, or scope (what the work includes " +
		"or leaves out). Do not ask about a local choice you can settle yourself from the repository and the evidence in front " +
		"of you — a reversible, in-repo decision is yours to make. When you ask, keep to these bounds, which the plan's " +
		"re-check enforces: one question of at most " + strconv.Itoa(decisionQuestionLimit) + " bytes on one line; " +
		"at most " + strconv.Itoa(decisionContextLines) + " lines of context, each at most " +
		strconv.Itoa(decisionContextLimit) + " bytes on one line; " + strconv.Itoa(decisionOptionMin) + " to " +
		strconv.Itoa(decisionOptionMax) + " options, each needing a non-empty label, value and cost of at most " +
		strconv.Itoa(decisionLabelLimit) + ", " + strconv.Itoa(decisionValueLimit) + " and " +
		strconv.Itoa(decisionCostLimit) + " bytes, each on one line. Put your recommendation first:\n\n" +
		"```plan-decision\n" +
		"{\"question\": \"…\", \"context\": [\"…\", \"…\"], \"options\": [{\"label\": \"…\", \"value\": \"…\", \"cost\": \"…\"}]}\n" +
		"```"
}

// PlanPrompt is the plan phase's prompt split into the plan projection's rules
// head and the ticket text the plan-files format instruction is appended to. A
// guided plan — the plan stage's own, which can carry the owner's answer back —
// may ask a decision instead of naming files.
func PlanPrompt(projection string, t Ticket, guided bool) (rules, prompt string, err error) {
	rules, ticket, err := RenderPromptParts(projection, t)
	if err != nil {
		return "", "", err
	}
	instruction := planFileListInstruction
	if guided {
		instruction += "\n\n" + planDecisionInstruction()
	}
	return rules, ticket + "\n\n" + instruction, nil
}

// planDecisionCorrectionPrompt is what a guided plan's one correction round
// receives: every bound its decision broke, each worded as the re-check words
// it, so the model can read all of what went wrong in the one round it gets.
func planDecisionCorrectionPrompt(err error) string {
	breaches := decisionBreaches(err)
	lines := make([]string, len(breaches))
	for i, b := range breaches {
		lines[i] = "- " + b.Error()
	}
	return "The plan-decision block you ended with broke the plan re-check's bounds:\n\n" +
		strings.Join(lines, "\n") + "\n\nReply with the corrected decision block and nothing else."
}

// errPlanFiles reports a plan agent's final message that carries no valid
// plan-files block.
var errPlanFiles = errors.New("plan agent's response carries no valid plan-files list")

// errPlanModel reports a plan artifact whose model is not one provider/model id.
var errPlanModel = errors.New("plan model is not a provider/model id")

// maxPlanModelBytes bounds the model a plan artifact carries: one provider/model
// id, with room to spare over the longest a plan is configured with.
const maxPlanModelBytes = 120

var planFilesBlock = regexp.MustCompile("(?s)```plan-files\\s*\\n(.*?)```")

// planDecisionBlock is the fenced block a guided plan ends with when it asks
// the owner a decision: the decision's JSON, one object.
var planDecisionBlock = regexp.MustCompile("(?s)```plan-decision\\s*\\n(.*?)```")

// parsePlanArtifacts reads the plan agent's final message for the artifact a
// plan phase produces: the plan-files list, or — when guided, where the plan
// may ask the owner a decision instead — the plan-decision request. Exactly one
// may be present, and a plan-decision block in a phase that cannot carry an
// answer back is refused.
func parsePlanArtifacts(text string, guided bool) (files []string, decision *Decision, err error) {
	requests := planDecisionBlock.FindAllStringSubmatch(text, -1)
	if len(requests) == 0 {
		files, err := parsePlanFiles(text)
		return files, nil, err
	}
	if guided && planFilesBlock.MatchString(text) {
		return nil, nil, fmt.Errorf("%w: the plan carries both a file list and a decision", errPlanFiles)
	}
	if !guided {
		return nil, nil, fmt.Errorf("%w: this phase cannot ask the owner a decision", errDecisionInvalid)
	}
	d, err := parseDecision(requests[len(requests)-1][1])
	if err != nil {
		return nil, nil, err
	}
	return nil, d, nil
}

// parsePlanFiles reads the plan agent's final message for the last plan-files
// block and returns its paths, repository-relative and non-empty.
func parsePlanFiles(text string) ([]string, error) {
	matches := planFilesBlock.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil, errPlanFiles
	}
	var files []string
	for _, line := range strings.Split(matches[len(matches)-1][1], "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !repoRelative(line) {
			return nil, fmt.Errorf("%w: %q is not a repository-relative path", errPlanFiles, truncate(line, logErrorLimit))
		}
		files = append(files, line)
	}
	if len(files) == 0 {
		return nil, errPlanFiles
	}
	return files, nil
}

// OutOfPlanFiles returns the edited files absent from the plan's file list.
func OutOfPlanFiles(edited, planned []string) []string {
	allowed := make(map[string]bool, len(planned))
	for _, f := range planned {
		allowed[f] = true
	}
	var extra []string
	for _, f := range edited {
		if !allowed[f] {
			extra = append(extra, f)
		}
	}
	return extra
}

// PlanStageResult is the plan stage's output for the trusted record job: the
// repository-relative files the plan names, the commit the plan was made
// against and the model the plan ran on, or — when the plan asked the owner a
// decision instead — that decision, or a checks-file stop with its rule. It
// travels as an artifact, since the model job's identity cannot write the run
// record.
type PlanStageResult struct {
	Files    []string  `json:"files"`
	BaseSHA  string    `json:"base_sha"`
	Model    string    `json:"model,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	// StopReason and StopDetail carry a checks-file stop from the model job to
	// the trusted record job, the only channel its identity cannot reach. Both
	// are empty on a plan result.
	StopReason StopReason `json:"stop_reason,omitempty"`
	StopDetail string     `json:"stop_detail,omitempty"`
}

// Check reports whether r is a usable plan stage result read back from the
// model job: either at least one file, each repository-relative, or one
// bounded decision — never both — a commit sha for the base, and one
// provider/model id for the model when it names one. The
// model job is untrusted, so the trusted record job re-checks its plan here
// before any record write.
func (r PlanStageResult) Check() error {
	if r.StopReason != "" {
		if r.StopReason != StopChecksConfigInvalid {
			return fmt.Errorf("%w: stop reason %q is not one a plan stage records", errPlanModel, r.StopReason)
		}
		if strings.TrimSpace(r.StopDetail) == "" {
			return fmt.Errorf("%w: stop reason %q carries no detail", errPlanModel, r.StopReason)
		}
		if len(r.StopDetail) > stopDetailLimit {
			return fmt.Errorf("%w: the stop detail is %d bytes, over %d", errPlanModel, len(r.StopDetail), stopDetailLimit)
		}
		if len(r.Files) > 0 || r.Decision != nil || r.BaseSHA != "" || r.Model != "" {
			return fmt.Errorf("%w: a stopped plan also carries a plan", errPlanFiles)
		}
		return nil
	}
	if r.StopDetail != "" {
		return fmt.Errorf("%w: a plan carries a stop detail with no stop reason", errPlanModel)
	}
	switch {
	case r.Decision != nil && len(r.Files) > 0:
		return fmt.Errorf("%w: the plan names files and asks a decision", errPlanFiles)
	case r.Decision != nil:
		if err := r.Decision.Check(); err != nil {
			return err
		}
	case len(r.Files) == 0:
		return fmt.Errorf("%w: the plan names no files", errPlanFiles)
	default:
		for _, f := range r.Files {
			if !repoRelative(f) {
				return fmt.Errorf("%w: %q is not a repository-relative path", errPlanFiles, truncate(f, logErrorLimit))
			}
		}
	}
	if !shaPattern.MatchString(r.BaseSHA) {
		return fmt.Errorf("plan base %q is not a commit sha", truncate(r.BaseSHA, logErrorLimit))
	}
	if r.Model != "" && (!ValidModel(r.Model) || len(r.Model) > maxPlanModelBytes) {
		return fmt.Errorf("%w: %q is not one provider/model id", errPlanModel, truncate(r.Model, logErrorLimit))
	}
	return nil
}

// EncodePlanStage renders r as the plan artifact's one-line JSON content, with
// its stop detail cut to the stopDetailLimit bytes Check admits.
func EncodePlanStage(r PlanStageResult) ([]byte, error) {
	// Encoding widens each invalid byte, so the length is judged after that.
	r.StopDetail = strings.ToValidUTF8(r.StopDetail, "\uFFFD")
	if len(r.StopDetail) > stopDetailLimit {
		r.StopDetail = truncate(r.StopDetail, stopDetailLimit-len("…"))
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ParsePlanStage decodes a plan artifact the model job wrote and checks it.
func ParsePlanStage(raw []byte) (PlanStageResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r PlanStageResult
	if err := dec.Decode(&r); err != nil {
		return PlanStageResult{}, fmt.Errorf("decoding the plan: %w", err)
	}
	if dec.More() {
		return PlanStageResult{}, errors.New("trailing data after the plan")
	}
	if err := r.Check(); err != nil {
		return PlanStageResult{}, err
	}
	return r, nil
}

// PlanRecord is the plan stage's own data on a run row, written by the trusted
// record-plan-stage job and read by the ticket job that carries it to the build.
// It is kept apart from Record so Finalize — which rewrites every field Record
// names and keeps those it does not — leaves the plan intact.
type PlanRecord struct {
	Files     []string  `firestore:"plan_files"`
	BaseSHA   string    `firestore:"plan_base_sha"`
	Model     string    `firestore:"plan_model"`
	SettledAt time.Time `firestore:"plan_settled_at"`
}
