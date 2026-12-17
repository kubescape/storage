// Package profileutil holds the profile write errors and the profile name
// helper of the file registry. It imports only the standard library, so
// clients can match these errors and split profile names without linking the
// file registry and its storage backend. Package file re-exports each name.
package profileutil

import (
	"errors"
	"strings"
)

var (
	// ErrObjectCompleted is returned when a write targets an object that is
	// already completed. Package file exports it as ObjectCompletedError.
	ErrObjectCompleted = errors.New("object is completed")
	// ErrObjectTooLarge is returned when a write would make an object larger
	// than the allowed size. Package file exports it as ObjectTooLargeError.
	ErrObjectTooLarge = errors.New("object is too large")
)

// SplitProfileName splits a profile name at its last hyphen into the name and
// the timestamp suffix. A name with no hyphen is returned whole, with an empty
// suffix.
func SplitProfileName(profileName string) (name string, tsSuffix string) {
	lastHyphenIndex := strings.LastIndex(profileName, "-")
	if lastHyphenIndex == -1 {
		// No hyphen found, so the whole string is the name, and suffix is empty
		return profileName, ""
	}
	name = profileName[:lastHyphenIndex]
	tsSuffix = profileName[lastHyphenIndex+1:]
	return name, tsSuffix
}
