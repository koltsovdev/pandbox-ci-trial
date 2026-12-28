package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
)

var updateMobileExamples = flag.Bool("update-mobile", false, "rewrite the golden mobile response examples")

// mobileExamples is the one directory of mobile contract examples. The
// app's parsing tests use copies of these files, each naming the commit it
// was copied from; a check that the two directories match byte for byte
// comes once both are in one tree.
const mobileExamples = "../mobileview/testdata"

func goldenMobileError(t *testing.T, name string, result *httptest.ResponseRecorder) {
	t.Helper()
	goldenMobileResponse(t, name, result)
}

// No content is represented by the status alone, with no JSON body.
func goldenMobileResponse(t *testing.T, name string, result *httptest.ResponseRecorder) {
	t.Helper()
	example := map[string]any{"status": result.Code}
	if result.Code == http.StatusNoContent {
		if result.Body.Len() != 0 {
			t.Fatal("unexpected body for 204")
		}
	} else {
		var body any
		if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		example["body"] = body
	}
	got, _ := json.MarshalIndent(example, "", "  ")
	got = append(got, '\n')
	path := filepath.Join(mobileExamples, name)
	if *updateMobileExamples {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (run with -update-mobile to create it)", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs:\n%s", path, got)
	}
}

// The mobile error answers, produced by the real gate and handlers, match
// the examples in testdata.
func TestMobileErrorExamplesMatchTheContract(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token, revoked := f.signIn(), f.signIn()
	if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	closed := minimalHandlerConfig(t, f.service)
	closed.PublicOrigin = "http://pandbox.example"
	unavailable, _, err := newRouter(closed)
	if err != nil {
		t.Fatal(err)
	}
	full := mobileStreamHandler(f, newPairServiceFixture(), newDeviceSlots(0))
	for name, serve := range map[string]func() *httptest.ResponseRecorder{
		"error_unauthorized_revoked.json": func() *httptest.ResponseRecorder {
			return f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), revoked))
		},
		"error_route_forbidden.json": func() *httptest.ResponseRecorder {
			return f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/api/v1/service-tokens", nil), token))
		},
		"error_mobile_unavailable.json": func() *httptest.ResponseRecorder {
			result := httptest.NewRecorder()
			unavailable.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), token))
			return result
		},
		"error_too_many_streams.json": func() *httptest.ResponseRecorder {
			result := httptest.NewRecorder()
			full.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil), token))
			return result
		},
	} {
		goldenMobileError(t, name, serve())
	}
}
