package docker

import (
	"context"
	"errors"
	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"net/http"
	"testing"
	"time"
)

func TestRetryAfterBelongsToProviderAttempt(t *testing.T) {
	first, wrapFirst := providerAttempt(context.Background())
	second, wrapSecond := providerAttempt(context.Background())
	request, _ := http.NewRequestWithContext(first, "GET", "http://docker/networks/identity", nil)
	captureRetryAfter(&http.Response{Request: request, StatusCode: 503, Header: http.Header{"Retry-After": []string{"45"}}})
	var fault *appRuntime.ProvisioningFault
	if err := wrapFirst(errdefs.ErrUnavailable); !errors.As(err, &fault) || fault.RetryAfter != 45*time.Second {
		t.Fatal("retry header discarded", err)
	}
	request = request.WithContext(second)
	captureRetryAfter(&http.Response{Request: request, StatusCode: 403, Header: http.Header{"Retry-After": []string{"99"}}})
	if err := wrapSecond(errdefs.ErrPermissionDenied); errors.As(err, &fault) {
		t.Fatal("concurrent operation inherited another request's hint")
	}
}

func TestDockerDiagnosticPathRedactsImageCoordinates(t *testing.T) {
	if value := safeDockerPath("/v1.48/images/user:private-password@registry/secret-project/workspace/json"); value != "/images/{identity}/json" {
		t.Fatalf("unsafe image coordinates in diagnostic: %s", value)
	}
}
