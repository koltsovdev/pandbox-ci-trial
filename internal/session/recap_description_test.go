package session

import "testing"

func TestTaskDescriptionIsPartOfCreationIdentity(t *testing.T) {
	request := CreateRequest{OwnerID: "owner", ProfileID: "profile", ProfileRevision: 1, LaunchMode: LaunchHeadless}
	original, err := createRequestFingerprint(request)
	if err != nil {
		t.Fatal(err)
	}
	request.TaskDescription = "Repository maintenance"
	described, err := createRequestFingerprint(request)
	if err != nil || described == original {
		t.Fatal("description is not frozen", err)
	}
	request.TaskDescription = ""
	replay, err := createRequestFingerprint(request)
	if err != nil || replay != original {
		t.Fatal("omitted description changed legacy identity", err)
	}
}
