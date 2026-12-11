package firestoredb

import (
	"errors"
	"testing"

	"github.com/candelahq/candela/pkg/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestClassifyCreateTaskBudgetError(t *testing.T) {
	if got := classifyCreateTaskBudgetError(nil, "task-1"); got != nil {
		t.Fatalf("classifyCreateTaskBudgetError(nil) = %v, want nil", got)
	}

	alreadyExistsErr := status.Error(codes.AlreadyExists, "document already exists")
	gotAlready := classifyCreateTaskBudgetError(alreadyExistsErr, "task-1")
	if !errors.Is(gotAlready, storage.ErrAlreadyExists) {
		t.Fatalf("expected errors.Is(err, storage.ErrAlreadyExists), got %v", gotAlready)
	}

	unavailableErr := status.Error(codes.Unavailable, "transient failure")
	gotOther := classifyCreateTaskBudgetError(unavailableErr, "task-1")
	if errors.Is(gotOther, storage.ErrAlreadyExists) {
		t.Fatalf("expected non-AlreadyExists error not to match ErrAlreadyExists: %v", gotOther)
	}
	if status.Code(errors.Unwrap(gotOther)) != codes.Unavailable {
		t.Fatalf("expected wrapped gRPC Unavailable status, got %v", gotOther)
	}
}
