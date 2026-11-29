package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	budgetpkg "github.com/ionalpha/flynn/budget"
	"github.com/ionalpha/flynn/goal"
	"github.com/ionalpha/flynn/governed"

	"github.com/ionalpha/flynn/harness"
	"github.com/ionalpha/flynn/llm"
	"github.com/ionalpha/flynn/llm/llmtest"
	"github.com/ionalpha/flynn/resource"
)

// blockingModel blocks in Generate until the context is cancelled, standing in for a
// process killed while a model call is in flight: the run is interrupted mid-step, before
// the step's job is completed, so the job is left leased by the dead worker. A send on
// entered (when set) says the call is in flight.
type blockingModel struct{ entered chan<- struct{} }

func (m blockingModel) Generate(ctx context.Context, _ llm.Request) (llm.Response, error) {
	select {
	case m.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

// interruptMidStep drives req and cancels it once its first model call is in flight,
// returning the run's id. Cancelling on a timer instead raced the run's setup: on a
// loaded race-enabled runner the timer could fire before the run had an id, or before
// any step was leased, which is not the interruption the resume tests are about.
func interruptMidStep(t *testing.T, req driveRequest) string {
	t.Helper()
	entered := make(chan struct{}, 1)
	req.model = blockingModel{entered: entered}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type outcome struct {
		id  string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		_, id, _, err := req.execute(ctx)
		done <- outcome{id, err}
	}()
	select {
	case <-entered:
	case o := <-done:
		t.Fatalf("run ended before its first model call: id %q, err %v", o.id, o.err)
	}
	cancel()
	o := <-done
	if o.id == "" {
		t.Fatalf("no run id from the interrupted run: %v", o.err)
	}
	return o.id
}

// TestResumeContinuesInterruptedRun is the regression for the resume hang: a run is
// interrupted while a step is in flight (leaving the step job leased), then resumed. With
// startup orphan recovery the resume re-dispatches the orphaned step at once and drives
// the run to completion, rather than stalling for the full lease TTL. The test timeout is
// far below that TTL, so a regression to the old behavior fails here instead of hanging.
func TestResumeContinuesInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	store := memStore(t)
	reg, err := governed.Registry()
	if err != nil {
		t.Fatal(err)
	}
	resources := store.Resources(reg)
	log := store.Log()

	// First run: block in the model call, then cancel to simulate the kill mid-step.
	runID := interruptMidStep(t, driveRequest{
		out:       &bytes.Buffer{},
		plan:      harness.Plan{},
		workdir:   dir,
		objective: "do the task",
		system:    defaultSystemPrompt,
		rstore:    resources,
		jq:        store.Jobs(),
		log:       log,
	})

	// Resume with a model that finishes in one turn. This must converge quickly.
	finish := llmtest.NewScripted(llmtest.SayText("resumed and finished the task"))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel2()
	var out2 bytes.Buffer
	result, _, _, rerr := driveRequest{
		out:       &out2,
		model:     finish,
		plan:      harness.Plan{},
		workdir:   dir,
		objective: "do the task",
		system:    defaultSystemPrompt,
		rstore:    resources,
		jq:        store.Jobs(),
		log:       log,
		resumeID:  runID,
	}.execute(ctx2)
	if rerr != nil {
		t.Fatalf("resume returned an error: %v\nout:\n%s", rerr, out2.String())
	}
	if finish.Calls() == 0 {
		t.Fatalf("resume did not re-dispatch the interrupted step (the model was never called)\nout:\n%s", out2.String())
	}
	if !strings.Contains(result, "resumed and finished") {
		t.Fatalf("resume did not drive the run to completion; result = %q\nout:\n%s", result, out2.String())
	}
}

// A run stored without a working directory or grant is adopted when the operator
// resumes it by id, and the output says so in one line.
func TestResumeAdoptsARunStoredWithoutARecord(t *testing.T) {
	ctx := t.Context()
	store := memStore(t)
	reg, err := governed.Registry()
	if err != nil {
		t.Fatal(err)
	}
	resources := store.Resources(reg)
	req := driveRequest{
		out: &bytes.Buffer{}, workdir: t.TempDir(), objective: "do the task",
		system: defaultSystemPrompt, rstore: resources, jq: store.Jobs(), log: store.Log(),
	}
	runID := interruptMidStep(t, req)

	parked, err := resources.Get(ctx, goal.Kind, resource.Scope{}, runID)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := goal.DecodeSpec(parked)
	if err != nil {
		t.Fatal(err)
	}
	spec.Confinement = nil
	if parked.Spec, err = json.Marshal(spec); err != nil {
		t.Fatal(err)
	}
	if _, err := resources.Put(ctx, parked); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	req.out, req.resumeID = &out, runID
	req.model = llmtest.NewScripted(llmtest.SayText("resumed and finished the task"))
	resumeCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	result, _, _, err := req.execute(resumeCtx)
	if err != nil || !strings.Contains(result, "resumed and finished") {
		t.Fatalf("resume = %q, %v\nout:\n%s", result, err, out.String())
	}
	if n := strings.Count(out.String(), "recorded no working directory or tool grant"); n != 1 {
		t.Fatalf("the adoption was reported %d times\nout:\n%s", n, out.String())
	}
}

// TestResumeRebuildsTheRunsGuards assembles a goal run with every guard the goal command
// can set, then assembles its resumption the way `flynn resume` does, and requires the two
// postures to match. A resume used to come back with none of them: no item verifier, so
// its first verify step failed the run with goal_no_verifier, and no spend cap, approval
// gate or outside-action gate.
func TestResumeRebuildsTheRunsGuards(t *testing.T) {
	ctx := t.Context()
	store := memStore(t)
	reg, err := governed.Registry()
	if err != nil {
		t.Fatal(err)
	}
	base := driveRequest{
		out: &bytes.Buffer{}, model: llmtest.NewScripted(llmtest.SayText("done")), workdir: t.TempDir(),
		objective: "do the task", system: defaultSystemPrompt, rstore: store.Resources(reg), jq: store.Jobs(), log: store.Log(),
	}
	first, err := base.withOptions(
		withShellPolicy(checkShell), withPlanning(), withLedgerProof(),
		withBudget(budgetpkg.Limits{Tokens: 400_000, Cost: 0.5}),
		withApproval([]string{"bash"}, nil), withAllowance([]string{"write"}, nil),
	).assembly().assemble(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := first.Posture()
	_ = first.Close()

	resumed := base
	resumed.resumeID = first.ID()
	resumed, err = resumed.resuming(ctx, t.TempDir(), checkShell)
	if err != nil {
		t.Fatal(err)
	}
	second, err := resumed.assembly().assemble(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	if got := second.Posture(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the resumed run's posture\n%+v\nwant the original run's\n%+v", got, want)
	}
}

// TestResumeGuardsRefusesAnExternalAgentRun: resume drives a native model, so continuing a
// run an external agent CLI drove would hand it to a different driver.
func TestResumeGuardsRefusesAnExternalAgentRun(t *testing.T) {
	if _, _, err := resumeGuards(governed.Posture{Mode: governed.ModeExternal}); err == nil {
		t.Fatal("resumeGuards accepted an external agent's run")
	}
	opts, fanout, err := resumeGuards(governed.Posture{Mode: governed.ModeFanout, Verifier: true})
	if err != nil || !fanout {
		t.Fatalf("a fan-out run: fanout %v, err %v", fanout, err)
	}
	var c driveConfig
	for _, o := range opts {
		o(&c)
	}
	if c.planning {
		t.Error("a fan-out resume turned on the single run's planning phase")
	}
}
