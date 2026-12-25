package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// reviewFindingsBlockInstruction ends every review prompt: the exact format the
// agent's final message must end with, since nothing external defines a review
// artifact format.
const reviewFindingsBlockInstruction = "End your final response with a fenced code block named review-findings: " +
	"leave it empty if the diff satisfies the ticket, or list every finding worth fixing, one per line, if it does not:\n\n" +
	"```review-findings\n```"

// reviewFindingsInstruction tells the review agent the exact format its
// final message must end with, since nothing external defines a review
// artifact format.
const reviewFindingsInstruction = "Review the diff above against the ticket's acceptance criteria. Do not edit any " +
	"files or run any shell commands: this phase is review only.\n\n" + reviewFindingsBlockInstruction + "\n\n" +
	findingGradesInstruction

// findingGradesInstruction asks every line of a review-findings block to begin
// with its grade, in the words splitGrade reads, so the pre-open review, the
// pull request review and each specialist grade findings alike.
const findingGradesInstruction = "Begin each line of the block with its grade, spelled exactly as one of these three, " +
	"and no list marker before it: `" + gradeHighWord + ":` when the change gives a wrong result, loses or exposes data, " +
	"or leaves an acceptance criterion unmet; `" + gradeMedWord + ":` for a missing test or an unhandled edge the ticket " +
	"does not name; `" + gradeLowWord + ":` for naming, comments, wording or style."

// ticketFindingPrefix marks a pre-open review finding that disputes the ticket
// rather than the diff: an acceptance criterion that is wrong, two that
// contradict each other, or one that contradicts code the change must keep. The
// instruction asks for it and the loop asks the fix round given a finding
// carrying it for the reading of the ticket closest to its text, so both read
// this one constant.
const ticketFindingPrefix = "ticket:"

// preOpenReviewInstruction is what the pre-open review pass asks for: the
// checks an interactive walkthrough makes by reading around the change, which
// the runner cannot make mechanically. It replaces reviewFindingsInstruction's
// shell refusal — searching the repository is how these are answered — while
// still forbidding edits, since a reviewer that changes what it reviews is
// reviewing its own work.
const preOpenReviewInstruction = preOpenReviewHead + preOpenRulesCheck + preOpenReviewTail

// fixReviewInstruction is preOpenReviewInstruction without preOpenRulesCheck,
// for the fix-review pass, which runs without the rules that check reads.
const fixReviewInstruction = preOpenReviewHead + preOpenReviewTail

const preOpenReviewHead = "Review the diff above against the ticket's acceptance criteria, and the code " +
	"around it. Do not edit any files; read and search the repository as much as you need.\n\n" +
	"Besides the diff itself, report:\n\n" +
	"- anything outside the diff the change leaves wrong: a caller that still assumes the old behaviour, a test " +
	"name or doc that now describes something else, an assertion pinned to a value the change moved.\n" +
	"- code the diff adds after an early return, where the return skips it for the cases the ticket is about.\n"

// preOpenRulesCheck asks for the rules in force, which only a pass carrying them can answer.
const preOpenRulesCheck = "- every rule in force for this run — the conventions in your instructions — that the diff breaks.\n"

const preOpenReviewTail = "- every fail-closed path the diff adds that no test exercises.\n\n" +
	reviewFindingsBlockInstruction + "\n\n" +
	findingGradesInstruction + "\n\n" +
	"If the ticket's acceptance criteria are wrong, contradict each other, or contradict code the change must keep, " +
	"that is a finding too, even when the diff has nothing else to fix: list it in the same review-findings block, " +
	"as its own line with `" + ticketFindingPrefix + "` right after its grade, as in `" + gradeHighWord + ": " +
	ticketFindingPrefix + " …`. Use that prefix for nothing else: the fix round given such a finding builds the " +
	"reading of the ticket closest to its text and states that reading."

const (
	gradeHighWord = "high"
	gradeMedWord  = "med"
	gradeLowWord  = "low"
)

// Grade is how much a review finding matters. The zero value is high, so a
// finding nothing graded counts as high.
type Grade int

const (
	// GradeHigh is a wrong result, lost or exposed data, or an unmet
	// acceptance criterion.
	GradeHigh Grade = iota
	// GradeMed is a missing test or an unhandled edge the ticket does not name.
	GradeMed
	// GradeLow is naming, comments, wording or style.
	GradeLow
)

// grades is every grade, highest first: the order the PR lists open findings in.
var grades = []Grade{GradeHigh, GradeMed, GradeLow}

var gradeWords = map[Grade]string{GradeHigh: gradeHighWord, GradeMed: gradeMedWord, GradeLow: gradeLowWord}

// String is the grade's word, as a review line and a summary spell it.
func (g Grade) String() string {
	if w, ok := gradeWords[g]; ok {
		return w
	}
	return fmt.Sprintf("Grade(%d)", int(g))
}

// MarshalText writes the grade's word, refusing a grade outside the three.
func (g Grade) MarshalText() ([]byte, error) {
	if _, ok := gradeWords[g]; !ok {
		return nil, fmt.Errorf("grade %d is not high, med or low", int(g))
	}
	return []byte(g.String()), nil
}

// UnmarshalText reads a grade's word, refusing any other: a record carries
// only what MarshalText wrote.
func (g *Grade) UnmarshalText(b []byte) error {
	for _, c := range grades {
		if string(b) == c.String() {
			*g = c
			return nil
		}
	}
	return fmt.Errorf("grade %q is not high, med or low", truncate(string(b), logErrorLimit))
}

// splitGrade is a review line's grade and the finding without it. A line that
// does not begin with one of the three grades and a colon, ungraded or graded
// another way, is high and keeps its whole text.
func splitGrade(line string) (Grade, string) {
	line = strings.TrimSpace(line)
	if word, rest, ok := strings.Cut(line, ":"); ok {
		for _, g := range grades {
			if strings.EqualFold(word, g.String()) {
				return g, strings.TrimSpace(rest)
			}
		}
	}
	return GradeHigh, line
}

// ReviewPrompt is the review pass's prompt: the branch's diff, the ticket,
// then the review-findings format instruction.
func ReviewPrompt(diff string, t Ticket) string {
	return reviewPrompt(diff, t, reviewFindingsInstruction)
}

// PreOpenReviewPrompt is the pre-open review pass's prompt: ReviewPrompt's diff
// and ticket, then the checks the pre-PR loop has to ask for rather than make.
func PreOpenReviewPrompt(diff string, t Ticket) string {
	return reviewPrompt(diff, t, preOpenReviewInstruction)
}

// fixReviewPrompt is PreOpenReviewPrompt without its check against the rules in force.
func fixReviewPrompt(diff string, t Ticket) string {
	return reviewPrompt(diff, t, fixReviewInstruction)
}

// reviewPrompt is the diff under review and the ticket, then instruction.
func reviewPrompt(diff string, t Ticket, instruction string) string {
	return reviewPromptWithGenerated(diff, t, instruction, 0, nil)
}

// reviewPromptWithGenerated is reviewPrompt with the generated files left out
// of the diff between the diff and the ticket.
func reviewPromptWithGenerated(diff string, t Ticket, instruction string, generatedLeftOut int, generatedNames []string) string {
	return "## Diff under review\n\n```diff\n" + diff + "\n```\n\n" +
		generatedPromptSection(generatedLeftOut, generatedNames) +
		"## Ticket\n\n" + t.Text() + "\n\n" + instruction
}

// errReviewFindings reports a review agent's final message that carries no
// valid review-findings block.
var errReviewFindings = errors.New("review agent's response carries no valid review-findings block")

var reviewFindingsBlock = regexp.MustCompile("(?s)```review-findings\\s*\\n(.*?)```")

// ParseReviewFindings reads the review agent's final message for the last
// review-findings block and returns its content, trimmed — empty when the
// review found nothing worth fixing.
func ParseReviewFindings(text string) (string, error) {
	matches := reviewFindingsBlock.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return "", errReviewFindings
	}
	return strings.TrimSpace(matches[len(matches)-1][1]), nil
}

// ErrReviewOutput reports a review agent's final message that carries no readable review-findings block.
var ErrReviewOutput = errors.New("findings unreadable")

// ErrReviewAllowance reports a review model whose run failed with the plan's
// allowance exhausted, which is the reviewer's own marker rather than an
// inference from the missing verdict.
var ErrReviewAllowance = errors.New("review model allowance exhausted")

// reviewSettingTail is how much of a failed review's stderr is read for a
// provider setting's refusal, which the provider prints last; a bounded tail
// keeps a phrase earlier in an echoed diff from relabelling the failure.
const reviewSettingTail = 4 << 10

// classifyReviewFailure classifies a failed review from the harness's own
// report alone: its structured events or a documented exit status, through the
// agent that ran it. A free-text marker with no harness report is an ordinary
// failure, because a review's merge can rest on an exhausted allowance and a
// PR's diff can print any phrase in its own stderr. A provider setting's
// refusal wins, since it names why the model never ran.
func classifyReviewFailure(agent Agent, provider, stdout, stderrTail string, exitErr error) (Outcome, StopReason) {
	if _, ok := providers.SettingFor(provider, stderrTail); ok {
		return OutcomeStopped, StopProviderSetting
	}
	if c, ok := agent.(reportClassifier); ok {
		return c.ClassifyReport(stdout, exitErr)
	}
	return OutcomeAgentFailed, StopAgentExit
}

// ReviewResult is what one model's review produced and cost.
type ReviewResult struct {
	Model string
	// Priced is whether the plan has a rate card for Model, so Cost is the runner's own figure.
	Priced bool
	Usage
	// Findings is the review-findings block's content, empty for a clean review.
	Findings string
	// Text is the start of the agent's final message.
	Text string
}

// Review runs prompt on model in dir and meters the run against the plan's rates.
//
// A run that fails, or outlives ctx, is an error; its message carries the end of
// the agent's stderr with every secret redacted. A failure the harness's own
// report names with a plan allowance marker is ErrReviewAllowance. A final
// message with no review-findings block is ErrReviewOutput, returned with the
// metered result.
func Review(ctx context.Context, agent Agent, model, dir, prompt string, secrets []string) (ReviewResult, error) {
	var out, errOut bytes.Buffer
	run := bindModel(agent, model)
	if err := run.Run(ctx, dir, "", prompt, "", &out, &errOut); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ReviewResult{}, fmt.Errorf("review agent on %s: %w", model, ctxErr)
		}
		stderr := errOut.String()
		if len(stderr) > reviewSettingTail {
			stderr = stderr[len(stderr)-reviewSettingTail:]
		}
		errOut.WriteString("\n" + err.Error())
		detail := redactedTail(errOut.Bytes(), smokeTextLimit, secrets)
		if _, reason := classifyReviewFailure(run, Provider(model), out.String(), stderr, err); reason == StopAllowanceExhausted {
			return ReviewResult{}, fmt.Errorf("%w: review agent on %s: %s", ErrReviewAllowance, model, detail)
		}
		return ReviewResult{}, fmt.Errorf("review agent on %s: %s", model, detail)
	}
	usage, err := meterUsage(bytes.NewReader(out.Bytes()), model, providers.RatesFor)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("metering %s: %w", model, err)
	}
	_, priced := providers.RatesFor(model)
	text, _ := FinalText(bytes.NewReader(out.Bytes()))
	res := ReviewResult{Model: model, Priced: priced, Usage: usage, Text: truncate(strings.TrimSpace(text), smokeTextLimit)}
	findings, err := ParseReviewFindings(text)
	if err != nil {
		return res, fmt.Errorf("%w: %w", ErrReviewOutput, err)
	}
	res.Findings = findings
	return res, nil
}
