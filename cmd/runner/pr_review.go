package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/linear"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("pr-review-context",
		"-pr <n> -out <path>  write a pull request's diff and the ticket it names, read from Linear",
		nil, runWithGetenv(prReviewContext))
	// Review pricing uses the file's rates: the review job holds no credentials to read the catalogue.
	registerCommand("pr-review",
		"-context <path> ...  review the context on each model in turn and write the verdict",
		nil, runWithGetenv(prReview))
	registerCommand("pr-review-post",
		"-pr <n> -verdict <path>  post the review comment and status, and decide the auto-merge request",
		nil, runWithGetenv(prReviewPost))
}

const (
	defaultPRReviewTimeout = 8 * time.Minute
	prReviewRequestTimeout = 30 * time.Second
	prReviewMarker         = "<!-- wingman-review -->"
	prReviewStatusContext  = "wingman-review"
	prReviewCommentAuthor  = "github-actions[bot]"
	autoMergeEligibleLabel = dispatcher.AutoMergeEligibleLabel
	// needsOwnerLabel marks a run's pull request the owner must look at. A review
	// adds it for a finding graded high, a protected path or a waiting migration,
	// and takes it off a PR pr-meta marked eligible once a review of a newer head
	// finds none.
	needsOwnerLabel      = "wingman:needs-owner"
	maxStatusDescription = 140
	// costFooterScale rounds a footer's summed cost to millionths of a dollar.
	costFooterScale          = 1e6
	maxPRReviewArtifactBytes = 1 << 20
	// reviewSHALen is how much of a head sha a review comment names.
	reviewSHALen = 12
)

// The reasons a pull request is not reviewed.
const (
	skipNoTicketID        = "no-ticket-id"
	skipTicketNotFound    = "ticket-not-found"
	skipDiffTooLarge      = "diff-too-large"
	skipDiffOnlyGenerated = "diff-only-generated"
	skipDiffStillTooLarge = "diff-still-too-large"
)

var skipDescriptions = map[string]string{
	skipNoTicketID:        "Not reviewed: no ticket id in the title or a ref/closes line",
	skipTicketNotFound:    "Not reviewed: Linear has no issue for the ticket id",
	skipDiffTooLarge:      "Not reviewed: the diff is too large to review",
	skipDiffOnlyGenerated: "Not reviewed: the diff changes only generated files",
	skipDiffStillTooLarge: "Not reviewed: the diff is still too large after leaving out generated files",
}

// The descriptions a review posts with its status. fix-await classifies a status
// by their prefixes, so the poster and the reader share the words rather than
// each holding its own copy. A status opens a sentence, so the no-verdict cause
// is capitalised there — "No verdict: allowance exhausted" — while the review
// comment's heading carries the same words lower-case.
const (
	cleanStatusDescription    = "Clean: no findings from "
	findingsStatusDescription = "Findings from "
	// noVerdictStatusPrefix opens both no-verdict descriptions, which differ in
	// the cause they name and not in what they ask of the owner.
	noVerdictStatusPrefix               = "No verdict: "
	noVerdictAllowanceStatusDescription = noVerdictStatusPrefix + "allowance exhausted; waits for the owner"
	noVerdictFailedStatusDescription    = noVerdictStatusPrefix + "failed; waits for the owner"
	// The same causes once the merge is requested: the status then never says the
	// pull request waits while it is set to merge.
	noVerdictAllowanceMergeStatusDescription = noVerdictStatusPrefix + "allowance exhausted; merges without review"
	noVerdictFailedMergeStatusDescription    = noVerdictStatusPrefix + "failed; merges without review"
)

// errReviewAppNoTeam fails a review whose ticket reads as missing because the
// review app's Linear user has lost its team, so it is not skipped as absent.
var errReviewAppNoTeam = errors.New("reading the ticket: the review app cannot see the team; is its Linear user suspended? Recover it as infra/README.md's \"Pull request review\" section says")

var (
	shaPattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runURLPattern = regexp.MustCompile(`^https://[A-Za-z0-9./_-]+$`)
	// reviewAtLine is the line a findings comment names its head on, and
	// reviewFenceLine the fence renderReviewComment opens the findings with.
	reviewAtLine    = regexp.MustCompile("^At `([0-9a-f]{" + strconv.Itoa(reviewSHALen) + "})`:$")
	reviewFenceLine = regexp.MustCompile("^(`{3,})text$")
)

// prReviewContext writes the context a pull request's review reads: the
// ticket its title or body names, read from Linear as the read-only review app,
// and its diff, pinned to the head sha it read. A pull request naming no
// ticket, naming one Linear lacks, or too large to review is skipped, with
// the reason as an output.
func prReviewContext(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	fs := flag.NewFlagSet("pr-review-context", flag.ContinueOnError)
	number := fs.Int("pr", 0, "the pull request to review")
	out := fs.String("out", "", "path to write the review context to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *number <= 0 || *out == "" {
		return errors.New("pr-review-context needs -pr and -out")
	}
	client := &http.Client{Timeout: prReviewRequestTimeout}
	gh := pullRequests{API: getenv("GITHUB_API_URL"), Token: getenv("GH_TOKEN"), Repo: getenv("GITHUB_REPOSITORY"), Client: client}
	issue := func(ctx context.Context, id string) (linear.Issue, error) {
		return readIssue(ctx, logger, getenv("GOOGLE_CLOUD_PROJECT"), client, id)
	}
	return writePRReviewContext(ctx, logger, gh, issue, *number, *out, getenv("GITHUB_OUTPUT"))
}

// writePRReviewContext is prReviewContext's work, with issue reading the ticket.
func writePRReviewContext(ctx context.Context, logger *slog.Logger, gh pullRequests, issue func(context.Context, string) (linear.Issue, error), number int, out, output string) error {
	p, err := gh.pull(ctx, number)
	if err != nil {
		return err
	}
	id, ok := runner.PRTicketID(p.Title, p.Body)
	if !ok {
		return skipReview(logger, output, number, skipNoTicketID)
	}
	diff, tooLarge, err := gh.diff(ctx, p.Base.SHA, p.Head.SHA, runner.MaxPRReviewRawDiffBytes)
	if err != nil {
		return err
	}
	if tooLarge {
		return skipReview(logger, output, number, skipDiffTooLarge)
	}
	generatedLeftOut := 0
	var generatedNames []string
	if len(diff) > runner.MaxPRReviewDiffBytes {
		cfg, cfgErr := mainChecksConfig(ctx, gh)
		if cfgErr != nil {
			logger.Warn("prReviewChecksConfigUnread", "pr", number, "path", runner.ChecksConfigPath, "err", cfgErr.Error())
			return skipReview(logger, output, number, skipDiffTooLarge)
		}
		if cfg == nil || len(cfg.Generated) == 0 {
			return skipReview(logger, output, number, skipDiffTooLarge)
		}
		filtered, omitted := runner.FilterGeneratedDiff(diff, cfg)
		if len(omitted) == 0 {
			return skipReview(logger, output, number, skipDiffTooLarge)
		}
		switch {
		case strings.TrimSpace(filtered) == "":
			return skipReview(logger, output, number, skipDiffOnlyGenerated)
		case len(filtered) > runner.MaxPRReviewDiffBytes:
			return skipReview(logger, output, number, skipDiffStillTooLarge)
		}
		diff = filtered
		generatedLeftOut = len(omitted)
		generatedNames = runner.CapGeneratedNames(omitted)
	}
	ticket, err := issue(ctx, id)
	if errors.Is(err, linear.ErrIssueNotFound) {
		return skipReview(logger, output, number, skipTicketNotFound)
	}
	if errors.Is(err, linear.ErrNoTeam) {
		return errReviewAppNoTeam
	}
	if err != nil {
		return err
	}
	c := runner.PRReviewContext{PR: number, HeadSHA: p.Head.SHA, Diff: diff,
		Ticket:           runner.PRReviewTicket(id, ticket.Title, ticket.Description, ticket.Labels),
		GeneratedLeftOut: generatedLeftOut, GeneratedNames: generatedNames}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if _, err := runner.ParsePRReviewContext(raw); err != nil {
		return err
	}
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		return fmt.Errorf("writing the review context: %w", err)
	}
	logger.Info("prReviewContext", "pr", number, "ticket", id, "headSHA", p.Head.SHA, "diffBytes", len(diff), "generatedLeftOut", generatedLeftOut)
	return writeOutputs(output, map[string]string{"skip": "false", "head_sha": p.Head.SHA,
		"generated_left_out": strconv.Itoa(generatedLeftOut)})
}

// skipReview reports a pull request that is not reviewed, and why.
func skipReview(logger *slog.Logger, output string, number int, reason string) error {
	logger.Info("prReviewSkipped", "pr", number, "reason", reason)
	return writeOutputs(output, map[string]string{"skip": "true", "skip_reason": reason})
}

// readIssue reads issue id with a read-scoped token minted from the review
// app's client credentials, revoking it before returning.
func readIssue(ctx context.Context, logger *slog.Logger, project string, client *http.Client, id string) (linear.Issue, error) {
	if project == "" {
		return linear.Issue{}, errors.New("missing environment: GOOGLE_CLOUD_PROJECT")
	}
	secretsClient, err := secretmanager.NewClient(ctx)
	if err != nil {
		return linear.Issue{}, fmt.Errorf("secret manager client: %w", err)
	}
	defer func() { _ = secretsClient.Close() }()
	return readIssueAs(ctx, logger, dispatcher.NewSecrets(project, secretsClient).Token, client, id)
}

// readIssueAs is readIssue with read reading the review app's secrets.
func readIssueAs(ctx context.Context, logger *slog.Logger, read func(context.Context, string) (string, error), client *http.Client, id string) (linear.Issue, error) {
	creds, err := linear.ReadCredentials(ctx, linear.ReviewApp, read, client)
	if err != nil {
		return linear.Issue{}, err
	}
	creds.Scope = linear.ReadScope
	return issueWith(ctx, logger, linear.NewPollSource(creds), client, "", id)
}

// issueWith reads issue id with tokens from src, revoking them before returning.
func issueWith(ctx context.Context, logger *slog.Logger, src *linear.PollSource, client *http.Client, endpoint, id string) (linear.Issue, error) {
	defer linear.RevokeAll(ctx, src, logger)
	var issue linear.Issue
	err := linear.DoRefreshing(ctx, src, func(token string) error {
		var err error
		issue, err = linear.Client{Endpoint: endpoint, Token: token, HTTP: client}.Issue(ctx, id)
		return err
	})
	return issue, err
}

// prReview reviews the context file on each model of the list in turn and
// writes the verdict, then runs the specialist of each review area the diff
// touches. A review no model completes is a no-verdict verdict, not a failure;
// it needs only the agent binary and its key.
func prReview(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	return prReviewWith(ctx, logger, getenv, args, runner.ReviewAreas(), time.Now)
}

// prReviewWith is prReview with the configured review areas and the clock the
// total review deadline counts from.
func prReviewWith(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string, areas []runner.ReviewArea, now func() time.Time) error {
	started := now()
	fs := flag.NewFlagSet("pr-review", flag.ContinueOnError)
	contextPath := fs.String("context", "", "the review context pr-review-context wrote")
	out := fs.String("out", "", "path to write the verdict to")
	models := fs.String("models", "", "the review models to try in order, comma-separated provider/model")
	timeout := fs.Duration("model-timeout", defaultPRReviewTimeout, "how long each model's review may run")
	agentImage := fs.String("agent-image", "", agentImageUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *contextPath == "" || *out == "" || strings.TrimSpace(*models) == "" || *timeout <= 0 {
		return errors.New("pr-review needs -context, -out, -models and a positive -model-timeout")
	}
	list := splitModels(*models, nil)
	if err := runner.ValidateReviewModels(list, runner.DefaultModel()); err != nil {
		return err
	}
	if err := runner.ValidateReviewAreas(areas, runner.DefaultModel()); err != nil {
		return err
	}
	pass := specialistPass(areas, started, now)
	_, err := withAgents(ctx, logger, agentSettings{Image: *agentImage}, ".", runner.Harnesses(getenv),
		func(contained []runner.Harness, _ func(context.Context, string) error) error {
			// No harness opt-in: a PR review runs unattended, so it admits no
			// harness that only the owner's own commands may opt in.
			agent := runner.NewRouter(runner.ProfileDiffReview, contained...)
			return runPRReview(ctx, logger, agent, list, *timeout, *contextPath, *out, getenv("GITHUB_STEP_SUMMARY"), runner.HarnessSecrets(getenv), pass)
		})
	return err
}

// specialistPass is the specialists' pass over areas for a review that began at
// started: none starts once the total review deadline has passed.
func specialistPass(areas []runner.ReviewArea, started time.Time, now func() time.Time) runner.SpecialistPass {
	return runner.SpecialistPass{Areas: areas, Deadline: started.Add(runner.PRReviewDeadline), Now: now}
}

// runPRReview is prReview's review of the context at contextPath, with the
// verdict written to out and its footer to summaryPath when that is set. pass
// holds the review areas and the deadline after which no specialist starts.
func runPRReview(ctx context.Context, logger *slog.Logger, agent runner.Agent, models []string, timeout time.Duration, contextPath, out, summaryPath string, secrets []string, pass runner.SpecialistPass) error {
	raw, err := readCapped(contextPath)
	if err != nil {
		return err
	}
	c, err := runner.ParsePRReviewContext(raw)
	if err != nil {
		return err
	}
	v, err := runner.ReviewPRWithSpecialists(ctx, agent, models, timeout, c, secrets, pass)
	if err != nil {
		return err
	}
	for _, a := range v.Attempts {
		logger.Info("prReviewAttempt", "pr", c.PR, "model", a.Model, "outcome", a.Outcome, "detail", a.Detail)
	}
	for _, s := range v.Specialists {
		logger.Info("prReviewSpecialist", "pr", c.PR, "name", s.Name, "outcome", s.Outcome, "reason", s.Reason, "model", s.Model, "cost", s.Cost)
		for _, a := range s.Attempts {
			logger.Info("prReviewSpecialistAttempt", "pr", c.PR, "name", s.Name, "model", a.Model, "outcome", a.Outcome, "detail", a.Detail)
		}
	}
	logger.Info("prReviewVerdict", "pr", c.PR, "outcome", v.Outcome, "model", v.Model, "cost", v.Usage.Cost)
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, encoded, 0o600); err != nil {
		return fmt.Errorf("writing the verdict: %w", err)
	}
	if summaryPath == "" {
		return nil
	}
	return appendFile(summaryPath, "Wingman review: "+v.Outcome+". "+verdictFooter(v)+"\n")
}

// readCapped reads at most maxPRReviewArtifactBytes of the file at path,
// leaving a longer file for its parser to refuse.
func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxPRReviewArtifactBytes+1))
}

// withStore runs fn with a Firestore client for the job's project, opened by open
// for the one read or write and closed with it.
func withStore(ctx context.Context, getenv func(string) string, open func(context.Context, string) (*firestore.Client, error), fn func(*firestore.Client) error) error {
	project := getenv("GOOGLE_CLOUD_PROJECT")
	if project == "" {
		return errors.New("missing environment: GOOGLE_CLOUD_PROJECT")
	}
	fsc, err := open(ctx, project)
	if err != nil {
		return fmt.Errorf("firestore client: %w", err)
	}
	defer func() { _ = fsc.Close() }()
	return fn(fsc)
}

// autoMergeSettings reads the owner's auto-merge settings.
type autoMergeSettings func(ctx context.Context) (store.AutoMergeSetting, error)

// storedAutoMergeSettings reads the settings from Firestore with the job's own
// credentials, opening the client for the one read: every review that read a
// ticket and a diff gets here, and a skipped or failed context does not.
func storedAutoMergeSettings(getenv func(string) string) autoMergeSettings {
	return func(ctx context.Context) (store.AutoMergeSetting, error) {
		var setting store.AutoMergeSetting
		err := withStore(ctx, getenv, store.OpenFirestore, func(fsc *firestore.Client) error {
			var err error
			setting, err = store.NewAutoMergeSwitches(fsc).Read(ctx)
			return err
		})
		return setting, err
	}
}

// settingsGate is what the owner's auto-merge settings hold a merge on, in the
// shape the review comment and the decline log both read: the zero note when the
// switch and repository's choice are on, no escaped PR holds it and a front-end
// change's project choice is on. Settings that cannot be read hold: eligibility
// was decided at pr-meta, and this is the last look before the request.
func settingsGate(setting store.AutoMergeSetting, err error, repository string, frontEnd bool) mergeNote {
	switch {
	case err != nil:
		return mergeNote{Reason: settingsUnreadReason, Words: "the owner's auto-merge settings could not be read", Detail: settingsUnreadDetail(err)}
	case !setting.Enabled:
		return mergeNote{Reason: dispatcher.AutoMergeReasonSwitchOff, Words: "the owner's auto-merge switch is off"}
	case setting.Escaped.PR > 0:
		return mergeNote{Reason: dispatcher.AutoMergeReasonEscaped, Words: setting.Escaped.Words(repository)}
	case !setting.RepositoryOn(repository):
		return mergeNote{Reason: dispatcher.AutoMergeReasonRepositoryOff, Words: dispatcher.RepositoryOffWords}
	case frontEnd && !setting.FrontEndOn(repository):
		return frontEndHold()
	}
	return mergeNote{}
}

// frontEndHold is the hold on a front-end change whose project's choice is off.
func frontEndHold() mergeNote {
	return mergeNote{Reason: string(runner.WaitFrontEnd), Words: "front-end changes wait for the owner"}
}

// frontEndInBody reports whether a pull request body marks it as a front-end
// change, by the hidden marker pr-meta gives it.
func frontEndInBody(body string) bool {
	return strings.Contains(body, frontEndBodyMarker)
}

// settingsUnreadDetail is what a CI job's log, which is public, says of a failed
// settings read: the error, except a malformed document's, which can name
// another repository.
func settingsUnreadDetail(err error) string {
	if errors.Is(err, store.ErrAutoMergeMalformed) {
		return "the stored settings are malformed: run `runner auto-merge` to see why"
	}
	return err.Error()
}

// logDetail is what a decline logs: the evidence behind it, or its words when
// there is none.
func (n mergeNote) logDetail() string {
	if n.Detail != "" {
		return n.Detail
	}
	return n.Words
}

// The decline reasons pr-review-post logs for a gate of its own; the others are
// the dispatcher's auto-merge tokens.
const (
	settingsUnreadReason   = "settings-unread"
	pullUnreadReason       = "pull-unread"
	notEligibleReason      = "not-eligible"
	highFindingReason      = "high-finding"
	labelFailedReason      = "needs-owner-label-failed"
	needsOwnerHeldReason   = "needs-owner"
	generatedLeftOutReason = "generated-left-out"
)

// mergeNote is what a review decided about the merge, and what its comment says
// about it: whether the request was made, and the gate that held it when it was
// not.
type mergeNote struct {
	// Requested is set when auto-merge was requested at the reviewed head.
	Requested bool
	// Reason is the holding gate's stable token, empty when the request was made.
	Reason string
	// Words is that gate for the review comment, empty when the request was made.
	Words string
	// Detail is the evidence behind the refusal for the log line, empty when none holds.
	Detail string
	// Withdraw is set when auto-merge was already requested and a finding graded
	// high, generated files left out of the reviewed diff, the owner's settings or
	// main's gate ask for that request to be withdrawn.
	Withdraw bool
	// Checks are the checks a requested merge waits for.
	Checks []string
	// FrontEndOff is set on a requested merge whose project's front-end choice is
	// off, so main's gate still judges the files the pull request changes.
	FrontEndOff bool
}

// mergeDecision decides whether a review requests the merge of p at the
// reviewed head: the owner's switch and the repository's choice are on with no
// escaped PR, a front-end change's project choice is on, and p is a run's, open,
// labelled eligible and still at the reviewed head. Neither a check's result nor
// a finding below high takes part in it: the review often posts before the
// checks finish, and main's rules hold the requested merge until they pass.
// Every refusal names the gate that held it, in the words the review comment
// carries.
//
// The settings are read before the label, so a switch turned off or an escape
// latched before the PR opened still names its own cause. Settings that hold also
// withdraw a request already made on a PR with the eligible label, whoever made
// it; one on a PR without the label is left alone.
func mergeDecision(ctx context.Context, p pull, reviewedSHA string, read autoMergeSettings, repository string) mergeNote {
	setting, err := read(ctx)
	if hold := settingsGate(setting, err, repository, frontEndInBody(p.Body)); hold.Reason != "" {
		hold.Withdraw = p.AutoMerge != nil && p.hasLabel(autoMergeEligibleLabel)
		return hold
	}
	if !mergeReady(p, reviewedSHA) {
		return mergeNote{Reason: notEligibleReason, Words: "the pull request is not eligible for auto-merge"}
	}
	return mergeNote{Requested: true, FrontEndOff: !setting.FrontEndOn(repository)}
}

// reviewGrades is what a review graded: whether it graded its findings at all,
// which a review that returned no verdict or could not be read did not, and the
// findings it graded high.
type reviewGrades struct {
	graded bool
	runner.FindingGrades
}

// gradesOf is what v graded, a verdict that could not be read grading nothing.
func gradesOf(v runner.PRVerdict, verdictErr error) reviewGrades {
	if verdictErr != nil || v.Outcome == runner.PRReviewNoVerdict {
		return reviewGrades{}
	}
	return reviewGrades{graded: true, FindingGrades: v.HighFindings()}
}

// highFindingNote holds the merge for g's high findings, saying so when every
// one of them is high only because it named no grade, and marking a request
// already made as to be withdrawn.
func highFindingNote(g reviewGrades, autoMergeRequested bool) mergeNote {
	words := "a finding is graded high"
	if g.Ungraded == g.High {
		words = "a finding names no grade, which counts as high"
	}
	return mergeNote{Reason: highFindingReason, Words: words, Withdraw: autoMergeRequested}
}

// labelAction is what a review does to a pull request's needs-owner label.
type labelAction string

const (
	labelKeep   labelAction = ""
	labelAdd    labelAction = "add"
	labelRemove labelAction = "remove"
)

// highHeld reports whether a finding g graded high holds p: a run's pull request
// still at the reviewed head.
func highHeld(p pull, reviewedSHA string, g reviewGrades) bool {
	return g.High > 0 && p.Head.SHA == reviewedSHA && strings.HasPrefix(p.Head.Ref, runner.BranchPrefix)
}

// needsOwnerAction is what a review does to p's needs-owner label. A finding
// graded high on a run's pull request at the reviewed head adds it, and so does a
// change to a protected path, a waiting migration or .github/, whatever the review
// graded, unless p carries it already. Otherwise a review that graded its findings
// at that head takes it off one pr-meta marked eligible, except while what p
// changes of the protected paths is unknown, a migration waits or generated files
// were left out of the diff, since the finding that added it may be in one of
// them. A pull request without the eligible label keeps it, so a front-end PR
// waiting for the owner keeps it.
func needsOwnerAction(p pull, reviewedSHA string, g reviewGrades, gate mainGate, generatedLeftOut int) labelAction {
	waits := len(gate.Protected) > 0 || gate.Migrations.Held()
	switch {
	case highHeld(p, reviewedSHA, g):
		return labelAdd
	case waits && !p.hasLabel(needsOwnerLabel):
		return labelAdd
	case waits || gate.ProtectedUnread || generatedLeftOut > 0:
		return labelKeep
	case g.graded && g.High == 0 && p.Head.SHA == reviewedSHA && p.hasLabel(autoMergeEligibleLabel) && p.hasLabel(needsOwnerLabel):
		return labelRemove
	}
	return labelKeep
}

// applyNeedsOwner makes action's label request, under its own window.
func applyNeedsOwner(ctx context.Context, gh pullRequests, number int, action labelAction) error {
	ctx, cancel := context.WithTimeout(ctx, prReviewRequestTimeout)
	defer cancel()
	if action == labelAdd {
		return gh.addLabel(ctx, number, needsOwnerLabel)
	}
	return gh.removeLabel(ctx, number, needsOwnerLabel)
}

// reviewDecision is what a review that read a ticket and a diff decides about
// the pull request: the needs-owner label, the merge, and whether a merge
// already requested is withdrawn. A finding graded high on a run's pull request
// at the reviewed head adds the label, requests no merge and withdraws one
// already requested. A review that graded nothing requests no merge of a pull
// request carrying the label, which it leaves in place. Any other review decides
// the merge by mergeDecision, which gates it on the owner's switch, the
// repository's choice and the escape latch. When generatedLeftOut is positive,
// a merge that would otherwise be requested is held with a generated-left-out
// note, and an already requested merge is withdrawn; it adds no needs-owner
// label. A label request that fails requests no merge. An eligible run's pull
// request at the reviewed head then passes main's gate, which can hold the merge
// and add the label but never requests one. One prReviewRequestTimeout window
// covers the pull request and the settings; main's gate and the label request
// each have their own. A step that cannot finish inside its window fails, which
// is a refusal, never a merge. A pull request that cannot be read requests
// nothing and changes no label, so the review still posts.
func reviewDecision(ctx context.Context, logger *slog.Logger, gh pullRequests, number int, reviewedSHA string, g reviewGrades, read autoMergeSettings, generatedLeftOut int, frontEndPaths string) mergeNote {
	readCtx, cancel := context.WithTimeout(ctx, prReviewRequestTimeout)
	defer cancel()
	p, err := gh.pull(readCtx, number)
	if err != nil {
		return mergeNote{Reason: pullUnreadReason, Words: "the pull request could not be read", Detail: err.Error()}
	}
	var note mergeNote
	switch {
	case highHeld(p, reviewedSHA, g):
		note = highFindingNote(g, p.AutoMerge != nil)
	case !g.graded && p.hasLabel(needsOwnerLabel):
		note = mergeNote{Reason: needsOwnerHeldReason, Words: "it carries `" + needsOwnerLabel + "` and this review graded no findings"}
	default:
		note = mergeDecision(readCtx, p, reviewedSHA, read, gh.Repo)
	}
	if generatedLeftOut > 0 && note.Requested {
		note = mergeNote{Reason: generatedLeftOutReason, Words: runner.GeneratedLeftOutPhrase(generatedLeftOut), Withdraw: p.AutoMerge != nil}
	}
	var gate mainGate
	if eligibleAtHead(p, reviewedSHA) {
		gate = readMainGate(ctx, gh, number, p.ChangedFiles, p.Head.SHA)
		// A fix round can add a front-end file after the body was written.
		if note.FrontEndOff && len(frontEnd(logger, false, gh.Repo, frontEndPaths, gate.Changed)) > 0 {
			gate.Holds = append(gate.Holds, frontEndHold())
		}
		if p.Base.Ref != mainBranch {
			gate.hold(baseNotMainReason, "it does not target `"+mainBranch+"`, whose rules decide a merge", nil)
		}
	}
	if action := needsOwnerAction(p, reviewedSHA, g, gate, generatedLeftOut); action != labelKeep {
		if err := applyNeedsOwner(ctx, gh, number, action); err != nil {
			logger.Warn("needsOwnerLabelFailed", "pr", number, "action", string(action), "err", err.Error())
			note = mergeNote{Reason: labelFailedReason, Words: "the needs-owner label could not be updated", Detail: err.Error(), Withdraw: note.Withdraw}
		}
	}
	return gate.apply(note, p.AutoMerge != nil)
}

// prReviewPost publishes a review: one marked comment, created or edited, and
// the wingman-review status on the reviewed sha. It writes merge=true for a
// review that read a ticket and a diff at the reviewed head, once the pull
// request is a run's, labelled eligible, open, not a draft and still at the
// reviewed sha, the owner's switch and repository's choice are on with no
// escaped PR holding it, and main's gate holds nothing; main's rules then hold
// the merge until the checks main's gate names pass. Of what the review reports,
// a finding graded high and generated files left out of the reviewed diff hold
// the merge: the high finding adds the needs-owner label to a run's pull request
// at the reviewed head, while the generated hold adds no label; either writes
// disable_auto_merge=true when auto-merge is already requested there, as the
// owner's settings and main's gate do when they hold it. Findings graded med or
// low, a high risk, a specialist that did not review and a review that returned
// no verdict all request the merge. A review that read nothing — a skipped
// ticket or a failed context — requests nothing and changes no label, because no
// review saw the head. A review whose verdict was read then has its calls and
// cost recorded, which never changes what was posted or decided.
func prReviewPost(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	return prReviewPostWith(ctx, logger, getenv, storedAutoMergeSettings(getenv), storedReviewRecorder(getenv), args)
}

// prReviewPostWith is prReviewPost with settings reading the owner's auto-merge
// switch and record storing the review's calls and cost.
func prReviewPostWith(ctx context.Context, logger *slog.Logger, getenv func(string) string, settings autoMergeSettings, record reviewRecorder, args []string) error {
	fs := flag.NewFlagSet("pr-review-post", flag.ContinueOnError)
	number := fs.Int("pr", 0, "the reviewed pull request")
	sha := fs.String("reviewed-sha", "", "the head sha the review read")
	verdictPath := fs.String("verdict", "", "the verdict pr-review wrote; absent when the review did not finish")
	skipReason := fs.String("skip-reason", "", "why pr-review-context skipped the review, empty when it did not")
	contextResult := fs.String("context-result", "", "the result of the context job")
	generatedLeftOut := fs.Int("generated-left-out", 0, "how many generated files the context job left out of the diff")
	frontEndPaths := fs.String("front-end-paths", "", "the WINGMAN_FRONT_END_PATHS variable, as pr-meta reads it")
	runURL := fs.String("run-url", "", "URL of the workflow run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *number <= 0 || !shaPattern.MatchString(*sha) {
		return errors.New("pr-review-post needs -pr and a -reviewed-sha")
	}
	if !runURLPattern.MatchString(*runURL) {
		*runURL = ""
	}
	v, verdictErr := readVerdict(*verdictPath)
	if verdictErr != nil {
		logger.Warn("prReviewVerdictRejected", "pr", *number, "err", verdictErr)
	}
	// The context job's own count, so a review job that left no verdict still holds the merge.
	v.GeneratedLeftOut = max(v.GeneratedLeftOut, *generatedLeftOut)
	gh := pullRequests{API: getenv("GITHUB_API_URL"), Token: getenv("GH_TOKEN"), Repo: getenv("GITHUB_REPOSITORY"),
		Client: &http.Client{Timeout: prReviewRequestTimeout}}
	// The comment and the status both state the decision, so the decision comes
	// first. Only a verdict that was read and returned one is graded.
	note := mergeNote{}
	if *skipReason == "" && *contextResult == "success" {
		g := gradesOf(v, verdictErr)
		note = reviewDecision(ctx, logger, gh, *number, *sha, g, settings, v.GeneratedLeftOut, *frontEndPaths)
		if !note.Requested {
			logger.Warn("prReviewMergeDeclined", "pr", *number, "reason", note.Reason, "detail", note.logDetail(), "ungraded", g.Ungraded)
		}
	}
	merge := note.Requested
	// Written before anything is posted: a withdrawal must not be lost when
	// GitHub refuses the comment or the status, while a request waits for both.
	outErr := writeOutputs(getenv("GITHUB_OUTPUT"), map[string]string{"merge": strconv.FormatBool(merge),
		"merge_checks": mergeChecksOutput(note), "disable_auto_merge": withdrawOutput(note.Withdraw)})
	post := planPost(*skipReason, *contextResult, v, verdictErr, *sha, *runURL, note)
	if post.comment != "" {
		if err := upsertComment(ctx, gh, *number, post.comment); err != nil {
			return errors.Join(err, outErr)
		}
	}
	if err := gh.setStatus(ctx, *sha, post.status); err != nil {
		return errors.Join(err, outErr)
	}
	logger.Info("prReviewPosted", "pr", *number, "state", post.status.State, "merge", merge)
	// Last, so the decision is written before the database is asked for anything
	// and a failed write changes nothing already published. Only a review whose
	// verdict was read has calls to record.
	if *skipReason == "" && *contextResult == "success" && verdictErr == nil {
		recordReview(ctx, logger, record, *number, *sha, v)
	}
	return outErr
}

// withdrawOutput is the step output asking for an auto-merge request to be
// withdrawn, empty when none is.
func withdrawOutput(withdraw bool) string {
	if withdraw {
		return "true"
	}
	return ""
}

// mergeChecksOutput is the step output naming the checks a requested merge waits
// for, as a JSON list, empty when no merge is requested.
func mergeChecksOutput(note mergeNote) string {
	if !note.Requested {
		return ""
	}
	raw, err := json.Marshal(note.Checks)
	if err != nil {
		return ""
	}
	return string(raw)
}

// readVerdict reads and validates the verdict at path.
func readVerdict(path string) (runner.PRVerdict, error) {
	if path == "" {
		return runner.PRVerdict{}, errors.New("no verdict")
	}
	raw, err := readCapped(path)
	if err != nil {
		return runner.PRVerdict{}, err
	}
	return runner.ParsePRVerdict(raw)
}

// commitStatus is one commit status as GitHub's statuses API takes it.
type commitStatus struct {
	State       string `json:"state"`
	Description string `json:"description"`
	Context     string `json:"context"`
	TargetURL   string `json:"target_url,omitempty"`
}

// postPlan is what pr-review-post publishes: a comment (empty for none) and the
// status.
type postPlan struct {
	comment string
	status  commitStatus
}

// planPost decides what a review publishes, given what the merge decision said.
// A skipped or failed context sets an error status and no comment; an unreadable
// or absent verdict is no verdict that failed, and a verdict whose every model
// reported an exhausted allowance is no verdict that says so. A clean review
// whose specialist reported findings is not clean: it posts a findings status
// naming the specialists. A no-verdict status says what the merge decision was,
// so it never tells the owner the pull request waits while it is set to merge.
func planPost(skipReason, contextResult string, v runner.PRVerdict, verdictErr error, sha, runURL string, note mergeNote) postPlan {
	status := func(state, description string) commitStatus {
		return commitStatus{State: state, Description: truncateRunes(description, maxStatusDescription), Context: prReviewStatusContext, TargetURL: runURL}
	}
	if skipReason != "" {
		description, ok := skipDescriptions[skipReason]
		if !ok {
			description = "Not reviewed: the review context was unreadable"
		}
		return postPlan{status: status("error", description)}
	}
	if contextResult != "success" {
		return postPlan{status: status("error", "Not reviewed: the pull request or its ticket could not be read")}
	}
	if verdictErr != nil {
		v = runner.PRVerdict{Outcome: runner.PRReviewNoVerdict, GeneratedLeftOut: v.GeneratedLeftOut}
	}
	comment := renderReviewComment(v, sha, runURL, note)
	specialists := specialistsWithFindings(v)
	switch v.Outcome {
	case runner.PRReviewClean:
		if len(specialists) > 0 {
			return postPlan{comment: comment, status: status("failure", findingsStatusDescription+strings.Join(specialists, ", ")+"; see the review comment")}
		}
		return postPlan{comment: comment, status: status("success", reviewStatusDescription(cleanStatusDescription+v.Model, v))}
	case runner.PRReviewFindings:
		from := v.Model
		if len(specialists) > 0 {
			from += " and " + strings.Join(specialists, ", ")
		}
		return postPlan{comment: comment, status: status("failure", findingsStatusDescription+from+"; see the review comment")}
	default:
		waits, merges := noVerdictFailedStatusDescription, noVerdictFailedMergeStatusDescription
		if v.AllowanceExhausted() {
			waits, merges = noVerdictAllowanceStatusDescription, noVerdictAllowanceMergeStatusDescription
		}
		if note.Requested {
			return postPlan{comment: comment, status: status("failure", merges)}
		}
		return postPlan{comment: comment, status: status("failure", reviewStatusDescription(waits, v))}
	}
}

// eligibleAtHead reports whether p is a run's pull request, labelled eligible by
// pr-meta, at the head this review read.
func eligibleAtHead(p pull, reviewedSHA string) bool {
	return strings.HasPrefix(p.Head.Ref, runner.BranchPrefix) && p.hasLabel(autoMergeEligibleLabel) && p.Head.SHA == reviewedSHA
}

// mergeReady reports whether a review may request auto-merge on p: eligible at
// the head this review read, still open and not a draft.
func mergeReady(p pull, reviewedSHA string) bool {
	return p.State == "open" && !p.Draft && eligibleAtHead(p, reviewedSHA)
}

// markedComment is the review comment this workflow posted: the first comment by
// its own author carrying the marker, which is the one upsertComment edits and
// fix-await reads, so both sides look at the same comment.
func markedComment(comments []comment) (comment, bool) {
	for _, c := range comments {
		if c.User.Login == prReviewCommentAuthor && strings.HasPrefix(c.Body, prReviewMarker) {
			return c, true
		}
	}
	return comment{}, false
}

// upsertComment edits the marked comment this workflow posted before, or creates one.
func upsertComment(ctx context.Context, gh pullRequests, number int, body string) error {
	comments, err := gh.comments(ctx, number)
	if err != nil {
		return err
	}
	if c, ok := markedComment(comments); ok {
		return gh.editComment(ctx, c.ID, body)
	}
	return gh.createComment(ctx, number, body)
}

// renderReviewComment is the review comment: the marker, the outcome, the
// risk line, what the merge decision was, the findings each led by its grade
// in a code fence, where GitHub renders no HTML, markdown or mention, a section
// for each specialist that ran, and a footer naming the model and its cost.
// The risk line comes before any findings and is derived from the verdict, so
// no finding can state it. note states what the review decided about the merge; the zero note is a
// review that decided nothing, which says nothing about one.
func renderReviewComment(v runner.PRVerdict, sha, runURL string, note mergeNote) string {
	var b strings.Builder
	b.WriteString(prReviewMarker + "\n")
	risk := riskLine(v.Risk())
	generated := generatedLeftOutNote(v)
	footer := "\n<sub>" + verdictFooter(v)
	if runURL != "" {
		footer += " · [run](" + runURL + ")"
	}
	footer += "</sub>\n"
	switch v.Outcome {
	case runner.PRReviewClean:
		opening := "No findings against the ticket's acceptance criteria at `" + shortSHA(sha) + "`."
		fmt.Fprintf(&b, "### Wingman review: clean\n\n%s\n\n%s\n", risk, sentence(opening, mergeWords(note, true)))
		if generated != "" {
			b.WriteString("\n" + generated + "\n")
		}
	case runner.PRReviewFindings:
		paragraph := mergeWords(note, true)
		if paragraph != "" {
			paragraph = "\n\n" + paragraph
		}
		fmt.Fprintf(&b, "### Wingman review: findings\n\n%s%s\n\n", risk, paragraph)
		if generated != "" {
			b.WriteString(generated + "\n\n")
		}
		// The specialist sections keep at least their headings and figures, which
		// they write whatever room is left them.
		least := renderSpecialists(v, sha, 0)
		b.WriteString(findingsBlock(sha, v.Findings, maxReviewCommentChars-utf8.RuneCountInString(b.String()+least+footer)))
	default:
		heading, opening := "no verdict: failed", "No review model returned a verdict at `"+shortSHA(sha)+"`."
		if v.AllowanceExhausted() {
			heading = "no verdict: allowance exhausted"
			opening = "No review model returned a verdict at `" + shortSHA(sha) + "`: every one reported its plan's allowance spent."
		}
		fmt.Fprintf(&b, "### Wingman review: %s\n\n%s\n\n%s\n", heading, risk, sentence(opening, mergeWords(note, false)))
		if generated != "" {
			b.WriteString("\n" + generated + "\n")
		}
		for _, a := range v.Attempts {
			fmt.Fprintf(&b, "\n- `%s`: %s", a.Model, a.Outcome)
		}
		b.WriteString("\n")
	}
	b.WriteString(renderSpecialists(v, sha, max(0, maxReviewCommentChars-utf8.RuneCountInString(b.String()+footer))))
	b.WriteString(footer)
	return b.String()
}

// generatedLeftOutNote is the one line a review comment carries for the
// generated files left out of the diff: how many, their names in code spans
// with control characters escaped, and that their absence is not a finding.
func generatedLeftOutNote(v runner.PRVerdict) string {
	if v.GeneratedLeftOut <= 0 {
		return ""
	}
	pronoun := "Their"
	if v.GeneratedLeftOut == 1 {
		pronoun = "Its"
	}
	note := runner.GeneratedLeftOutPhrase(v.GeneratedLeftOut)
	if len(v.GeneratedNames) > 0 {
		spans := make([]string, len(v.GeneratedNames))
		for i, name := range v.GeneratedNames {
			spans[i] = codeSpan(escapeControl(name))
		}
		note += ": " + strings.Join(spans, ", ")
		if more := v.GeneratedLeftOut - len(spans); more > 0 {
			note += fmt.Sprintf(" and %d more", more)
		}
	}
	return note + ". " + pronoun + " absence is not a finding."
}

// escapeControl renders every control character and line break visibly, so a
// name never starts a new line in the comment.
func escapeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r) || r == '\u2028' || r == '\u2029':
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// setToMergeWords opens what a review comment says of a pull request whose merge
// it requests. fix-await reads them back, to leave that merge time to land.
const setToMergeWords = "This pull request is set to merge once "

// mergeWords is what a review comment says about the merge decision: the gate
// that held it, or that it is set to merge once the checks it names pass. A
// review that returned no verdict says it merges without one, since none
// happened. The zero note decides nothing, so it says nothing.
func mergeWords(note mergeNote, reviewed bool) string {
	switch {
	case note.Requested && reviewed:
		return setToMergeWords + checksPass(note.Checks) + " at this head."
	case note.Requested:
		return "This pull request is to be merged without review once " + checksPass(note.Checks) + " at this head."
	case note.Withdraw:
		return "Auto-merge was already requested and is to be withdrawn, so this pull request waits for the owner: " + note.Words + "."
	case note.Words != "":
		return "Auto-merge is not requested, so this pull request waits for the owner: " + note.Words + "."
	}
	return ""
}

// sentence is base followed by another sentence on the same line, or base alone
// when there is none.
func sentence(base, next string) string {
	if next == "" {
		return base
	}
	return base + " " + next
}

// reviewComment is what a posted review comment says: the head its At line names
// — empty when it names none, as a clean or no-verdict comment with no specialist
// findings does — the findings its fenced block holds, with the mention
// neutralisation reversed, and the findings of each specialist section that has
// any, in the order they appear.
type reviewComment struct {
	SHA         string
	Findings    string
	Specialists []specialistFindings
}

// allFindings is the general findings and then each specialist's, one block of
// lines for the fix round to work from.
func (c reviewComment) allFindings() string {
	parts := []string{}
	for _, f := range append([]string{c.Findings}, specialistTexts(c.Specialists)...) {
		if strings.TrimSpace(f) != "" {
			parts = append(parts, f)
		}
	}
	return strings.Join(parts, "\n")
}

// specialistTexts is the findings of each specialist section, in order.
func specialistTexts(specialists []specialistFindings) []string {
	texts := make([]string, len(specialists))
	for i, s := range specialists {
		texts[i] = s.Findings
	}
	return texts
}

// shortSHA is the head a review comment names, as renderReviewComment writes it.
func shortSHA(sha string) string {
	if len(sha) <= reviewSHALen {
		return sha
	}
	return sha[:reviewSHALen]
}

// parseReviewComment reads a comment renderReviewComment wrote: the head its At
// line names and the findings block under it, un-neutralised so a finding reads
// as the review wrote it, then each specialist section's findings the same way.
// The general findings are the first block after the first At line, as ever; a
// comment naming no head reports no findings, which is what a clean or
// no-verdict comment says. When a clean review has specialist findings the head
// is the first section's At line. It reports false when any findings block is
// unreadable — opened with no closing fence — and still names the head it read,
// so a caller can tell another head's comment from this one's.
func parseReviewComment(body string) (reviewComment, bool) {
	general, sections := readReviewSections(strings.Split(body, "\n"))
	c, readable := readFindingsBlock(general)
	for _, section := range sections {
		found, ok := readFindingsBlock(section.lines)
		readable = readable && ok
		if c.SHA == "" {
			c.SHA = found.SHA
		}
		if found.Findings != "" {
			c.Specialists = append(c.Specialists, specialistFindings{Name: section.name, Findings: found.Findings})
		}
	}
	return c, readable
}

// readFindingsBlock reads the first At line of lines and the fenced block after
// it. Lines with no At line hold no findings; an At line whose block never
// closes is unreadable.
func readFindingsBlock(lines []string) (reviewComment, bool) {
	at := -1
	var c reviewComment
	for i, line := range lines {
		if m := reviewAtLine.FindStringSubmatch(line); m != nil {
			at, c.SHA = i, m[1]
			break
		}
	}
	if at < 0 {
		return reviewComment{}, true
	}
	open, fence := -1, ""
	for i := at + 1; i < len(lines); i++ {
		if m := reviewFenceLine.FindStringSubmatch(lines[i]); m != nil {
			open, fence = i, m[1]
			break
		}
	}
	if open < 0 {
		return c, false
	}
	for i := open + 1; i < len(lines); i++ {
		if lines[i] == fence {
			c.Findings = unneutralise(strings.Join(lines[open+1:i], "\n"))
			return c, true
		}
		// fenced makes the fence longer than any backtick run in its block, so a run
		// that long is the next block's fence, and this one was never closed.
		if backtickRun(lines[i]) >= len(fence) {
			return c, false
		}
	}
	return c, false
}

// verdictFooter names the model that reviewed, its tokens and the cost of every
// attempt. A review with specialists totals the tokens, the cost and the attempts
// across the general review and each specialist section the comment shows.
func verdictFooter(v runner.PRVerdict) string {
	usage, cost, attempts := reviewTotals(v)
	footer := usageLine(v.Model, usage, cost, attempts)
	if len(configuredSpecialists(v)) > 0 {
		footer += ", specialists included"
	}
	return footer
}

// reviewTotals is the tokens, the dollar figure and the attempts of the general
// review and every configured specialist, as the footer prints them and the
// review's record stores them.
func reviewTotals(v runner.PRVerdict) (usage runner.Usage, cost float64, attempts int) {
	for _, a := range v.Attempts {
		cost += a.Cost
	}
	usage, attempts = v.Usage, len(v.Attempts)
	specialists := configuredSpecialists(v)
	for _, s := range specialists {
		cost += s.Cost
		usage.Input += s.Usage.Input
		usage.Output += s.Usage.Output
		attempts += len(s.Attempts)
	}
	if len(specialists) > 0 {
		// A sum of several floats carries binary noise ($0.30000000000000004); a
		// review with no specialist is left as it always printed.
		cost = math.Round(cost*costFooterScale) / costFooterScale
	}
	return usage, cost, attempts
}

// neutralise breaks every @mention, so a finding cannot notify anyone.
func neutralise(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "@", "@\u200b")
}

// unneutralise restores the mentions neutralise broke, so a finding read back
// from a comment is the one the review wrote.
func unneutralise(s string) string {
	return strings.ReplaceAll(s, "@\u200b", "@")
}

// backtickRun is the longest run of backticks in s.
func backtickRun(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// fenced puts s in a code fence longer than any run of backticks it holds.
func fenced(s string) string {
	fence := strings.Repeat("`", max(3, backtickRun(s)+1))
	return fence + "text\n" + s + "\n" + fence
}

// truncateRunes caps s at n bytes on a character boundary.
func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
