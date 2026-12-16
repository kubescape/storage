package file

import (
	"testing"

	"github.com/kubescape/storage/pkg/registry/file/profileutil"
)

// TestProfileUtilReExports checks that package file re-exports the very
// values of package profileutil, so errors.Is and message checks match either.
func TestProfileUtilReExports(t *testing.T) {
	if ObjectCompletedError != profileutil.ObjectCompletedError {
		t.Error("ObjectCompletedError is not profileutil.ObjectCompletedError")
	}
	if ObjectTooLargeError != profileutil.ObjectTooLargeError {
		t.Error("ObjectTooLargeError is not profileutil.ObjectTooLargeError")
	}
	name, suffix := SplitProfileName("replicaset-nginx-1234")
	if name != "replicaset-nginx" || suffix != "1234" {
		t.Errorf("SplitProfileName = (%q, %q)", name, suffix)
	}
}
