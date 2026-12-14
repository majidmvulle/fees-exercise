package workflow_test

import (
	"encoding/json"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"

	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func TestDataConverter_ReadsPayloadsWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	// A newer build added a field, and a bill it started is now read by this one: during a rolling deploy, or after
	// a rollback.
	input := &workflowv1.BillWorkflowInput{Bill: newBill(t), Limits: &workflowv1.Limits{MaxLineItems: 10}}
	payload := withUnknownField(t, input)

	var got workflowv1.BillWorkflowInput
	if err := workflow.DataConverter().FromPayload(payload, &got); err != nil {
		t.Fatalf("FromPayload: %v", err)
	}

	if !proto.Equal(&got, input) {
		t.Errorf("FromPayload = %v, want %v", &got, input)
	}
}

func TestDataConverter_WritesWhatTheDefaultWrites(t *testing.T) {
	t.Parallel()

	// Histories recorded with the default converter must replay, and payloads this one writes must read the same way.
	input := &workflowv1.BillWorkflowInput{Bill: newBill(t)}

	ours, err := workflow.DataConverter().ToPayload(input)
	if err != nil {
		t.Fatalf("ToPayload: %v", err)
	}

	theirs, err := converter.GetDefaultDataConverter().ToPayload(input)
	if err != nil {
		t.Fatalf("default ToPayload: %v", err)
	}

	if got, want := string(ours.GetMetadata()["encoding"]), string(theirs.GetMetadata()["encoding"]); got != want {
		t.Errorf("encoding = %q, want the default's %q", got, want)
	}
}

// withUnknownField encodes message as Temporal does, then adds a field its type doesn't have.
func withUnknownField(t *testing.T, message proto.Message) *commonpb.Payload {
	t.Helper()

	payload, err := converter.GetDefaultDataConverter().ToPayload(message)
	if err != nil {
		t.Fatalf("ToPayload: %v", err)
	}

	var fields map[string]any
	if err := json.Unmarshal(payload.GetData(), &fields); err != nil {
		t.Fatalf("decoding the payload's JSON: %v", err)
	}

	fields["addedLater"] = "a value this build has no field for"

	if payload.Data, err = json.Marshal(fields); err != nil {
		t.Fatalf("encoding the payload's JSON: %v", err)
	}

	return payload
}
