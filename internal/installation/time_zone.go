package installation

import (
	"errors"
	"path"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // The Manager image need not ship system zoneinfo.
)

var (
	ErrInvalidTimeZone  = errors.New("invalid owner time zone")
	ErrTimeZoneConflict = errors.New("time zone revision conflict")
)

var timeZoneIdentifier = regexp.MustCompile(`^[A-Za-z0-9_+.-]+(/[A-Za-z0-9_+.-]+)*$`)

// System zoneinfo can also contain machine-specific settings and alternate trees.
var hostZoneinfoRoots = map[string]struct{}{
	"Local": {}, "localtime": {}, "posixrules": {}, "Factory": {},
	"posix": {}, "right": {},
}

type TimeZoneSettings struct {
	TimeZone string `json:"time_zone" bson:"time_zone"`
	Revision int64  `json:"revision" bson:"revision"`
}

func ValidateTimeZone(name string) error {
	if !timeZoneIdentifier.MatchString(name) || name == "." || path.Clean(name) != name {
		return ErrInvalidTimeZone
	}
	root, _, _ := strings.Cut(name, "/")
	if _, rejected := hostZoneinfoRoots[root]; rejected {
		return ErrInvalidTimeZone
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ErrInvalidTimeZone
	}
	return nil
}
