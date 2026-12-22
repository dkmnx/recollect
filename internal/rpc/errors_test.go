package rpc

// audit: behavior - storage errors return a stable path-free message.
// audit: regression - an append failure would leak absolute host paths to the
// adapter, and a split store would look like a transient storage fault.
// audit: coverage gap - error mapping had no direct test.
// audit: seam - the test calls the production mapper with wrapped errors.

import (
	"fmt"
	"testing"

	"github.com/dkmnx/recollect/internal/memory"
)

func TestEngineFailureHidesPaths(t *testing.T) {
	err := fmt.Errorf("engine: create C:\\Users\\softw\\secret\\.engine: boom")
	got := engineFailure(err)
	if got == nil || got.Code != CodeStorage {
		t.Fatalf("engineFailure = %+v, want storage code", got)
	}
	if got.Message != "storage_failure" {
		t.Fatalf("message = %q, want storage_failure", got.Message)
	}
}

func TestEngineFailureNamesProjectSplit(t *testing.T) {
	// The coded message carries both directories; the mapper must drop them
	// and still tell the caller this is not a transient fault.
	err := memory.Errorf(memory.CodeProjectIdentitySplit,
		"project root C:\\Users\\softw\\secret already has a store at C:\\Users\\softw\\secret\\.local")
	got := engineFailure(err)
	if got == nil || got.Code != CodeStorage || got.Message != "project_identity_split" {
		t.Fatalf("engineFailure = %+v, want a distinct project split message", got)
	}
}

func TestJobsFailureNamesProjectSplit(t *testing.T) {
	err := memory.Errorf(memory.CodeProjectIdentitySplit,
		"project root C:\\Users\\softw\\secret already has a store")
	got := jobsFailure(err)
	if got == nil || got.Code != CodeStorage || got.Message != "project_identity_split" {
		t.Fatalf("jobsFailure = %+v, want a distinct project split message", got)
	}
}

func TestJobsFailureHidesPaths(t *testing.T) {
	err := fmt.Errorf("jobs: open C:\\Users\\softw\\secret\\.engine: boom")
	got := jobsFailure(err)
	if got == nil || got.Code != CodeStorage || got.Message != "storage_failure" {
		t.Fatalf("jobsFailure = %+v, want stable storage error", got)
	}
}
