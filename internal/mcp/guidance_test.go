package mcp

// audit: behavior a project-identity split reaches the model with a
// remediation sentence and no host path.
// audit: regression every unknown memory error collapsed to "memory
// operation failed", which hid the split and its remediation.
// audit: coverage gap guidance() had no test.
// audit: seam none; the test calls guidance with a coded memory error.

import (
	"strings"
	"testing"

	"github.com/dkmnx/recollect/internal/memory"
)

func TestGuidanceNamesProjectIdentitySplit(t *testing.T) {
	err := memory.Errorf(memory.CodeProjectIdentitySplit,
		"project root C:\\work\\app already has a store at C:\\state\\projects\\app-1")
	got := guidance(err, "build-cmd")
	if got == nil || !strings.Contains(got.Error(), "merge or remove") {
		t.Fatalf("guidance = %v, want the split remediation", got)
	}
	if strings.ContainsAny(got.Error(), "/\\") {
		t.Fatalf("guidance = %q, want no host path", got)
	}
}
