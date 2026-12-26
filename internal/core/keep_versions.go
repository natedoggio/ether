package core

import "regexp"

// KeepFirstVersion is by which kept titles know the version that each of them has at first.
const KeepFirstVersion = "auto"

var keepVersionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// KeepVersionID reports whether a version of kept titles can have this id.
func KeepVersionID(id string) bool { return keepVersionID.MatchString(id) }
