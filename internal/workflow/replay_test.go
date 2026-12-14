package workflow_test

import (
	"path/filepath"
	"testing"

	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

// TestBillWorkflow_ReplaysRecordedHistories replays histories recorded from real runs through the current workflow
// code. Bills stay open for a month or more, so a worker deployed mid-period replays histories its predecessor
// wrote. A change that would make the workflow decide differently on those histories fails here; it must go behind
// workflow.GetVersion, and its old branch stays until no bill that started before it remains open.
//
// Each file is the JSON from `temporal workflow show --output json` for a bill that ran to the end, with the worker
// identity and sticky task queue host replaced by placeholders. Record a new one whenever the workflow gains a path
// these don't cover.
func TestBillWorkflow_ReplaysRecordedHistories(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join("testdata", "histories", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("finding recorded histories: %v (found %d)", err, len(paths))
	}

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()

			replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
				DataConverter: workflow.DataConverter(),
			})
			if err != nil {
				t.Fatalf("creating the replayer: %v", err)
			}

			replayer.RegisterWorkflowWithOptions(workflow.BillWorkflow,
				sdkworkflow.RegisterOptions{Name: workflow.WorkflowName})

			if err := replayer.ReplayWorkflowHistoryFromJSONFile(nil, path); err != nil {
				t.Errorf("replaying %s: %v", path, err)
			}
		})
	}
}
