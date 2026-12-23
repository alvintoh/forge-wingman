package main

import (
	"cloud.google.com/go/firestore"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"golang.org/x/oauth2/google"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
	"github.com/alvintoh/forge-wingman/internal/webhook"
)

func init() {
	registerCommand("plan-stage",
		"-ticket-file <path> -out <path>  run the plan phase alone and write its file list for the record job",
		envStage, runWithEnv(planStage), withRates())
	registerCommand("record-plan-stage",
		"-run-id <id> -plan-file <path>  re-check the plan, record it, settle it and wake the dispatcher",
		envRun, runWithEnv(recordPlanStage))
}

// cloudPlatform is the OAuth scope the runner's own Cloud Run calls need.
const cloudPlatform = "https://www.googleapis.com/auth/cloud-platform"

// jobSuccess is the result GitHub reports for a job that completed. It is what
// record-plan-stage requires before it will read a plan artifact: any other
// result means the stage stopped, and there is no artifact to read.
const jobSuccess = "success"

// planStage is the model job's half of the two-stage dispatch: it runs
// the plan phase alone, under the plan profile's read-only harnesses, and writes
// the plan artifact the trusted record-plan-stage job re-checks. It holds the
// model job's identity, so it can neither read nor write a run record.
func planStage(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-stage", flag.ContinueOnError)
	planModels := fs.String("plan-models", runner.DefaultPlanModel(), "the plan phase's models in order, comma-separated provider/model; later ones are backups")
	pointer := fs.String("pointer", runner.DefaultPointer, "object naming the current rule-stack sha")
	ticketFile := fs.String("ticket-file", "", "path to the run's ticket, as the ticket subcommand wrote it")
	out := fs.String("out", "", "path to write the plan artifact to")
	agentImage := fs.String("agent-image", "", agentImageRequiredUsage)
	agentEgress := fs.String("agent-egress", "", agentEgressUsage)
	runID := fs.String("run-id", "", runIDProgressUsage)
	claimAttempt := fs.String("attempt", "", attemptProgressUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("no -out path to write the plan to")
	}
	if err := requireImages(map[string]string{"agent-image": *agentImage}); err != nil {
		return err
	}
	t, err := readTicket(*ticketFile)
	if err != nil {
		return err
	}
	plan := splitModels(*planModels, []string{runner.DefaultPlanModel()})
	_, err = withAgents(ctx, logger, agentSettings{Image: *agentImage, Egress: *agentEgress, Plan: plan}, ".", e.harnesses,
		func(contained []runner.Harness, probe func(context.Context, string) error) error {
			e.harnesses = contained
			gcs, err := storage.NewClient(ctx)
			if err != nil {
				return fmt.Errorf("storage client: %w", err)
			}
			defer func() { _ = gcs.Close() }()

			logger = logger.With("attempt", e.attemptID, "ticket", t.ID)
			completions := store.NewBucket(gcs, e.project+"-completions")
			res, err := runner.PlanStage(ctx, runner.BuildDeps{
				Projections: store.NewBucket(gcs, e.project+"-projections"),
				Completions: completions,
				PlanAgent:   runner.NewRouter(runner.ProfilePlan, e.harnesses...),
				AgentProbe:  probe,
				Progress:    progressReporter(logger, e, *runID, *claimAttempt, string(runner.PhasePlan), completions),
				Logger:      logger,
				Now:         time.Now,
			}, runner.BuildConfig{
				AttemptID:  e.attemptID,
				Repo:       ".",
				TempDir:    e.tempDir,
				Pointer:    *pointer,
				PlanModels: plan,
				Secrets:    e.secrets,
				Identity:   e.identity,
				Ticket:     t,
				Guided:     true,
			})
			return finishPlanStage(logger, res, err, *out)
		})
	return err
}

// finishPlanStage logs and returns a failed plan stage, or writes a successful
// one's artifact to out.
func finishPlanStage(logger *slog.Logger, res runner.PlanStageResult, err error, out string) error {
	if err != nil {
		logger.Error("planStageFailed", "err", err)
		var stop *runner.StopError
		if errors.As(err, &stop) && stop.Reason == runner.StopChecksConfigInvalid {
			detail := stop.Error()
			if stop.Err != nil {
				detail = stop.Err.Error()
			}
			raw, encErr := runner.EncodePlanStage(runner.PlanStageResult{
				StopReason: stop.Reason,
				StopDetail: detail,
			})
			if encErr != nil {
				return encErr
			}
			if werr := os.WriteFile(out, raw, 0o600); werr != nil {
				return fmt.Errorf("writing the plan: %w", werr)
			}
			return nil
		}
		// The plan stage reports no summary, so every other failure is a failed
		// run rather than a stop the record job would judge.
		return fmt.Errorf("%w: %w", errRunFailed, err)
	}
	raw, err := runner.EncodePlanStage(res)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		return fmt.Errorf("writing the plan: %w", err)
	}
	logger.Info("planStageDone", "files", len(res.Files), "base", res.BaseSHA)
	return nil
}

// recordPlanStage is the trusted half of the two-stage dispatch: it
// re-checks the plan the model job produced, writes it and its base onto the run
// record, settles the run's plan reservation, then wakes the dispatcher for the
// build stage. It is the only writer of the plan stage's data, since the model
// job cannot reach a run record.
//
// A plan that asked the owner a decision takes the other branch: the run is
// suspended onto that decision, holding no runner and no reservation, and the
// dispatcher is woken to post the question in the run's agent session. An
// auto-pilot run takes the recommended option instead and returns to the queue.
//
// A plan stage that ended any other way wrote no artifact to record, so the run
// is stopped here: no other job would release the reservation it holds.
func recordPlanStage(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("record-plan-stage", flag.ContinueOnError)
	runID := fs.String("run-id", "", "run record to write the plan onto")
	planFile := fs.String("plan-file", "", "path to the plan artifact the plan-stage job wrote")
	dispatcherURI := fs.String("dispatcher-uri", "", "Cloud Run run endpoint of the dispatcher job to wake")
	runURL := fs.String("run-url", "", "URL of this plan stage's workflow run")
	planStageResult := fs.String("plan-stage-result", "", "how the plan-stage job ended, as GitHub reports it: success, failure or cancelled")
	claimAttempt := fs.String("attempt", "", "attempt the dispatcher claimed the run at, empty for a run dispatched without one")
	if err := fs.Parse(args); err != nil {
		return err
	}
	attempt, err := parseClaimAttempt(*claimAttempt)
	if err != nil {
		return err
	}
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	if *planStageResult == "" {
		return errors.New("no -plan-stage-result to say how the plan stage ended")
	}
	if *planStageResult == jobSuccess && *dispatcherURI == "" {
		return errors.New("no -dispatcher-uri to wake the dispatcher")
	}
	fsc, err := recordsClient(ctx, e.project, *runID)
	if err != nil {
		return err
	}
	defer func() { _ = fsc.Close() }()
	queue := store.NewQueue(fsc)
	if *planStageResult != jobSuccess {
		// GitHub reports a closed set of results here. An unrecognised one still
		// ends the run — anything else would leave it holding its reservation —
		// but it is named, since nothing else would show it.
		if *planStageResult != "failure" && *planStageResult != "cancelled" && *planStageResult != "skipped" {
			logger.Warn("planStageResultUnknown", "result", *planStageResult)
		}
		return stopPlanStage(ctx, logger, queue, *runID, "the plan stage "+*planStageResult, *runURL)
	}
	raw, err := os.ReadFile(*planFile)
	if err != nil {
		// The stage reported success, so its artifact is what this job records:
		// one it cannot read — an upload that never landed, an artifact past its
		// day — is a plan this run will never have. Stopping it keeps the
		// reservation from being the only thing left holding the run.
		return errors.Join(
			stopPlanStage(ctx, logger, queue, *runID, "the plan artifact could not be read", *runURL),
			fmt.Errorf("reading the plan artifact: %w", err),
		)
	}
	plan, err := runner.ParsePlanStage(raw)
	if err != nil {
		return errors.Join(stopPlanStage(ctx, logger, queue, *runID, "the plan artifact did not re-check", *runURL), err)
	}
	if plan.StopReason != "" {
		return stopPlanStageAt(ctx, logger, queue, *runID, plan.StopReason, plan.StopDetail, *runURL)
	}
	switch {
	case plan.Decision != nil:
		// The plan asked the owner a decision: park the run so it holds no
		// runner and no reservation, and let the dispatcher post the question.
		// The URL is what the waiting notice links to, and what the resumed run
		// reads back, so a decision carrying none is refused rather than stored
		// as a dead link.
		if err := validRunURL(*runURL); err != nil {
			return err
		}
		if takesRecommendation(ctx, logger, fsc, queue, *runID) {
			err = queue.TakeRecommendation(ctx, *runID, *plan.Decision, *runURL, time.Now())
		} else {
			err = queue.Suspend(ctx, *runID, *plan.Decision, *runURL, time.Now())
		}
		if err != nil {
			return err
		}
	default:
		if err := store.NewRecords(fsc).WritePlan(ctx, *runID, runner.PlanRecord{
			Files:     plan.Files,
			BaseSHA:   plan.BaseSHA,
			Model:     plan.Model,
			SettledAt: time.Now(),
		}); err != nil {
			return err
		}
		if err := queue.SettlePlan(ctx, *runID, attempt); err != nil {
			return fmt.Errorf("settling %s's plan reservation: %w", *runID, err)
		}
	}
	client, err := google.DefaultClient(ctx, cloudPlatform)
	if err != nil {
		return fmt.Errorf("google credentials: %w", err)
	}
	if err := wakeAfterPlan(ctx, logger, webhook.Job{RunURI: *dispatcherURI, Client: client, Requests: store.NewPollClock(fsc)}, *runID); err != nil {
		return err
	}
	if plan.Decision != nil {
		logger.Info("planStageSuspended", "run", *runID, "options", len(plan.Decision.Options))
		return nil
	}
	logger.Info("planStageRecorded", "run", *runID, "files", len(plan.Files), "base", plan.BaseSHA)
	return nil
}

// stopPlanStage ends a run whose plan stage left nothing the trusted half can
// record: the row leaves the queue with the detail named, and the plan
// reservation is released. It returns an error so the step that stopped the run
// is red as well, which is the only way the reason reaches a reader of the job.
//
// The stage's own reason — a workflow change, a projection miss — stays in the
// plan job's log, so the detail carries that job's URL when the caller has one.
func stopPlanStage(ctx context.Context, logger *slog.Logger, queue *store.Queue, runID, detail, runURL string) error {
	return stopPlanStageAt(ctx, logger, queue, runID, runner.StopPlanStageFailed, detail, runURL)
}

// stopPlanStageAt ends a run with reason and detail, appending the stage's run
// URL when it is valid.
func stopPlanStageAt(ctx context.Context, logger *slog.Logger, queue *store.Queue, runID string, reason runner.StopReason, detail, runURL string) error {
	if validRunURL(runURL) == nil {
		detail += " (" + runURL + ")"
	}
	if err := queue.Stop(ctx, runID, reason, detail, time.Now()); err != nil {
		return err
	}
	logger.Info("planStageStopped", "run", runID, "reason", string(reason), "detail", detail)
	return fmt.Errorf("%w: %s", errRunFailed, detail)
}

// validRunURL reports whether s is a plan stage's own workflow-run URL — the
// shape run.yml passes, and what the waiting notice links to. An https URL that
// is not an actions run is refused: it would be stored and carried into the
// notice as a link that goes nowhere useful.
// takesRecommendation reports whether the run's next decision is settled by
// auto-pilot. An unreadable record or decision history falls back to asking the owner.
func takesRecommendation(ctx context.Context, logger *slog.Logger, fsc *firestore.Client, queue *store.Queue, runID string) bool {
	rec, err := store.NewRecords(fsc).GetRecord(ctx, runID)
	if err != nil {
		logger.Warn("decisionModeUnread", "run", runID, "err", err.Error())
		return false
	}
	answered, err := queue.Decisions(ctx, runID)
	if err != nil {
		logger.Warn("decisionsUnread", "run", runID, "err", err.Error())
		return false
	}
	return rec.DecisionMode.TakesRecommendation(len(answered))
}

func validRunURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || !strings.Contains(u.Path, "/actions/runs/") {
		return errors.New("-run-url must be this plan stage's https actions-run URL")
	}
	return nil
}
