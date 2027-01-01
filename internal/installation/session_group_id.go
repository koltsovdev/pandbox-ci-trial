package installation

import "regexp"

var sessionGroupID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validSessionGroupID(id string) bool { return sessionGroupID.MatchString(id) }
