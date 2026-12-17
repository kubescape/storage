package file

import (
	"errors"
	"fmt"
	"testing"

	"github.com/kubescape/storage/pkg/registry/file/profileutil"
)

// TestProfileUtilReExports checks that package file re-exports the very
// values of package profileutil, so errors.Is and message checks match either.
func TestProfileUtilReExports(t *testing.T) {
	if ObjectCompletedError != profileutil.ErrObjectCompleted {
		t.Error("ObjectCompletedError is not profileutil.ErrObjectCompleted")
	}
	if ObjectTooLargeError != profileutil.ErrObjectTooLarge {
		t.Error("ObjectTooLargeError is not profileutil.ErrObjectTooLarge")
	}
	if !errors.Is(fmt.Errorf("wrapped: %w", profileutil.ErrObjectCompleted), ObjectCompletedError) {
		t.Error("errors.Is does not match a wrapped profileutil.ErrObjectCompleted against ObjectCompletedError")
	}
	if !errors.Is(fmt.Errorf("wrapped: %w", ObjectTooLargeError), profileutil.ErrObjectTooLarge) {
		t.Error("errors.Is does not match a wrapped ObjectTooLargeError against profileutil.ErrObjectTooLarge")
	}
	if ObjectCompletedError.Error() != "object is completed" || ObjectTooLargeError.Error() != "object is too large" {
		t.Error("error messages changed")
	}
	name, suffix := SplitProfileName("replicaset-nginx-1234")
	if name != "replicaset-nginx" || suffix != "1234" {
		t.Errorf("SplitProfileName = (%q, %q)", name, suffix)
	}
}
