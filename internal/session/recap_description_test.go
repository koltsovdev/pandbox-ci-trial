package session

import (
	"strings"
	"testing"
)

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

func TestDisplayTitle(t *testing.T) {
	codex := &AgentSelection{Kind: "codex"}
	claude := &AgentSelection{Kind: "claude"}
	tools := []Tool{{Name: "claude"}, {Name: "codex"}}
	const repo = "group/nested/project"
	for _, tc := range []struct {
		name   string
		record Record
		want   string
	}{
		{"owner title", Record{Title: "  Release checks ", TaskDescription: "secret task"}, "Release checks"},
		{"task before agent", Record{Title: " ", TaskDescription: " Audit links · group/project ", RepositoryPath: repo, AgentSelection: claude}, "Audit links · group/project"},
		{"task with lines", Record{TaskDescription: "Audit links\nProduce a report"}, "Audit links\nProduce a report"},
		{"codex", Record{TaskDescription: " \n ", RepositoryPath: repo, AgentSelection: codex}, "Codex @ project"},
		{"selection before tools", Record{RepositoryPath: repo, AgentSelection: claude, Tools: tools}, "Claude Code @ project"},
		{"tool priority", Record{RepositoryPath: repo, Tools: tools}, "Codex @ project"},
		{"claude tool", Record{RepositoryPath: repo, Tools: tools[:1]}, "Claude Code @ project"},
		{"explicit claude", Record{AgentSelection: claude}, "Claude Code"},
		{"implicit claude", Record{Tools: tools[:1]}, "Sandbox"},
		{"explicit codex", Record{AgentSelection: codex, CreationOrigin: CreationOriginAPI}, "API session"},
		{"missing agent", Record{RepositoryPath: repo, CreationOrigin: CreationOriginAPI}, "API session"},
		{"unsafe path", Record{RepositoryPath: "https://example.org/team/private", AgentSelection: codex}, "Sandbox"},
		{"web", Record{CreationOrigin: CreationOriginWeb, DisplayIdentity: &DisplayIdentity{Name: "io"}}, "Sandbox"},
		{"exact limit", Record{TaskDescription: strings.Repeat("🚀", 128)}, strings.Repeat("🚀", 128)},
		{"whole characters", Record{TaskDescription: strings.Repeat("🚀", 129)}, strings.Repeat("🚀", 127) + "…"},
		{"interactive name", Record{LaunchMode: LaunchInteractive, DisplayIdentity: &DisplayIdentity{Name: "io"}, RepositoryPath: repo, TaskDescription: "task"}, "io"},
		{"interactive repository", Record{LaunchMode: LaunchInteractive, RepositoryPath: repo}, repo},
		{"interactive fallback", Record{LaunchMode: LaunchInteractive, ID: "123456789"}, "Sandbox 12345678"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := tc.record
			if record.LaunchMode == "" {
				record.LaunchMode = LaunchHeadless
			}
			if got := publicRecord(record).DisplayTitle; got != tc.want {
				t.Fatalf("display title = %q, want %q", got, tc.want)
			}
		})
	}
}
