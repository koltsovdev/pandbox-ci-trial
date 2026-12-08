package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestServiceImageResolutionKeepsExactPlatformDigest(t *testing.T) {
	index := "sha256:52c42cbab240b3c5b1748582cc13ef46d521ddacae002bbbda645cebed270ec0"
	amd64 := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	arm64 := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tag := func(name string) string {
		return fmt.Sprintf(`{"name":%q,"digest":%q,"images":[{"os":"linux","architecture":"amd64","digest":%q},{"os":"linux","architecture":"arm64","digest":%q}]}`, name, index, amd64, arm64)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/repositories/library/mongo/tags/4.4.29":
			fmt.Fprint(w, tag("4.4.29"))
		case "/v2/repositories/library/mongo/tags/latest":
			fmt.Fprint(w, tag("latest"))
		case "/v2/repositories/library/mongo/tags":
			fmt.Fprintf(w, `{"results":[%s]}`, tag("4.4.29"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	resolver := ServiceImageResolver{Client: server.Client(), Endpoint: server.URL}
	for _, selector := range []environment.Selector{{Kind: environment.SelectExact, Version: "4.4.29"}, {Kind: environment.SelectLatest}} {
		key := ServiceConfig{Platform: "linux/arm64"}.ComponentKey("services", "mongo")
		chunk, err := resolver.DiscoverComponentChunk(context.Background(), ComponentCatalog{Key: key}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		release, _, err := ResolveComponentSelector(ComponentCatalog{Releases: chunk.Releases, Latest: chunk.Latest}, selector, time.Now())
		manifest := environment.Service{Version: release.Version, PlatformDigest: release.PlatformDigest, Image: "docker.io/library/mongo@" + release.IndexDigest}
		if err != nil || manifest.Version != "4.4.29" || manifest.PlatformDigest != arm64 || manifest.Image != "docker.io/library/mongo@"+index {
			t.Fatalf("resolution for %+v = %+v, %v", selector, manifest, err)
		}
	}
}

func TestServiceImageCredentialFaultsKeepTheirSpecificCode(t *testing.T) {
	for _, reason := range []string{appRuntime.RegistryCredentialsInvalid, appRuntime.RegistryCredentialsMissing} {
		resolver := ServiceImageResolver{EnsureImage: func(context.Context, string, string) (string, error) {
			return "", &appRuntime.ProvisioningFault{Reason: reason, Cause: errors.New("the Docker config.json is not a valid Docker configuration")}
		}}
		err := resolver.Materialize(t.Context(), environment.Service{Image: "docker.io/library/mongo@sha256:new"}, "linux/amd64")
		var classified *ClassifiedError
		if !errors.As(err, &classified) || classified.Code != reason || classified.Class != FailureConfiguration || classified.Stage != "service_images" ||
			classified.Details != "the Docker config.json is not a valid Docker configuration" {
			t.Fatalf("%s was not kept as a specific diagnostic: %#v", reason, err)
		}
	}
}
