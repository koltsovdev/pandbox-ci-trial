package mongodb

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestOnlyDefiniteCredentialValidationRejectionsAreMarked(t *testing.T) {
	validation := mongo.WriteErrors{{Code: 121}}
	for _, tc := range []struct {
		name     string
		err      error
		rejected bool
	}{
		{"validation", mongo.WriteException{WriteErrors: validation}, true},
		{"write concern", mongo.WriteException{WriteErrors: validation, WriteConcernError: &mongo.WriteConcernError{Code: 64}}, false},
		{"other operation error", mongo.WriteException{WriteErrors: mongo.WriteErrors{{Code: 11000}}}, false},
		{"EOF", io.ErrUnexpectedEOF, false},
		{"deadline", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := credentialVersionWriteError(tc.err)
			if errors.Is(got, credentials.ErrWriteRejected) != tc.rejected {
				t.Fatalf("classification = %v, want definite rejection %v", got, tc.rejected)
			}
			if writeoutcome.MayHaveSaved(got) == tc.rejected {
				t.Fatalf("may have been saved = %v for %v", !tc.rejected, got)
			}
			if tc.rejected {
				var serverError mongo.WriteException
				if !errors.As(got, &serverError) || !serverError.HasErrorCode(121) {
					t.Fatalf("classification lost the original rejection: %v", got)
				}
			}
		})
	}
}
