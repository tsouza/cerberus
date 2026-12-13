package engine

import "errors"

// Stage names the pipeline stage a [StageError] came from.
type Stage string

// The stages an [Engine] reports an error from.
const (
	// StageSetup is a request the engine cannot run at all: no Lang, no
	// plan, or a client that lacks a capability the route needs.
	StageSetup Stage = "setup"
	// StageParse is the Lang's Parse step: parsing the query text and
	// lowering it to a plan.
	StageParse Stage = "parse"
	// StageProjectSamples is the Lang's ProjectSamples step.
	StageProjectSamples Stage = "project samples"
	// StageEmit is rendering the plan as SQL.
	StageEmit Stage = "emit"
	// StageExecute is running the SQL on ClickHouse.
	StageExecute Stage = "execute"
	// StageSolverExecute is running a solver-routed (route B) plan.
	StageSolverExecute Stage = "solver execute"
	// StageSolverDrain is draining a solver-routed plan's rows.
	StageSolverDrain Stage = "solver drain"
)

// StageError is an error the engine raised in one stage of the pipeline.
// Its text is `engine: <stage>: <cause>`; a head that answers the cause
// in its reference backend's own words reads [StageError.Err] instead,
// and a head classifying the failure by stage reads [StageError.Stage].
type StageError struct {
	Stage Stage
	Err   error
}

func (e *StageError) Error() string { return "engine: " + string(e.Stage) + ": " + e.Err.Error() }

// Unwrap exposes the stage's cause to errors.Is / errors.As.
func (e *StageError) Unwrap() error { return e.Err }

// stageError wraps err as the error of stage.
func stageError(stage Stage, err error) error { return &StageError{Stage: stage, Err: err} }

// The setup failures: a caller wiring the engine wrongly, never a query.
var (
	errNilLang          = errors.New("nil Lang")
	errNilPlan          = errors.New("nil plan")
	errNoSolverExecutor = errors.New("solver routed without an Executor")
	errNoCursorQuerier  = errors.New("client does not implement CursorQuerier")
)
