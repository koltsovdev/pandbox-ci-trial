package recap

import (
	"context"
	"errors"
)

type Setting struct {
	Enabled  bool  `bson:"recap_enabled" json:"recap_enabled"`
	Revision int64 `bson:"revision" json:"revision"`
}

var ErrRevisionConflict = errors.New("recap setting revision conflict")

type DefaultReader interface {
	LoadRecapDefault(context.Context, string) (Setting, error)
}

// Enabled reads the compatibility default for a target written before the
// flag existed. New targets always freeze an explicit choice.
func Enabled(flag *bool) bool { return flag == nil || *flag }

func Resolve(ctx context.Context, repository any, owner string, requested *bool) (*bool, error) {
	if requested != nil {
		value := *requested
		return &value, nil
	}
	var value bool
	if reader, ok := repository.(DefaultReader); ok {
		setting, err := reader.LoadRecapDefault(ctx, owner)
		if err != nil {
			return nil, err
		}
		value = setting.Enabled
	}
	return &value, nil
}
