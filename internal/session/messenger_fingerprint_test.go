package session

import "testing"

func TestMessengerKeepsLegacySandboxCreateFingerprints(t *testing.T) {
	// Captured by building the unmodified 56ea2970.
	for _, tc := range []struct {
		all         bool
		fingerprint string
	}{
		{false, "b3cb64ac62ade3ca4bcb2253d2adf4f37bb8658f7f9356c92a48518a5c37ac75"},
		{true, "b9b1452e2ff4c36da5f8482c7301a274f8cb66a0c90e3d10994fadaca2bcae48"},
	} {
		got, err := createRequestFingerprint(CreateRequest{RepositoryID: "42", ProfileID: "profile", ProfileRevision: 1, LaunchMode: LaunchHeadless, Messenger: tc.all})
		if got != tc.fingerprint || err != nil {
			t.Fatalf("messenger=%v fingerprint = %s, %v", tc.all, got, err)
		}
	}
}
