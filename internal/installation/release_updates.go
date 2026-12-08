package installation

import "errors"

var ErrReleaseUpdatePreferenceConflict = errors.New("release update preference revision conflict")

type ReleaseUpdatePreference struct {
	Enabled  bool  `bson:"enabled"`
	Revision int64 `bson:"revision"`
}
