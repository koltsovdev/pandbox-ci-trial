package mobileview

import (
	"fmt"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// One message of every kind about a card, with the text its agent reads. The
// tests of the conversation produce each of them with the code that writes the
// messages, so the example cannot drift from the server.
func TestFeedAnswerExamples(t *testing.T) {
	const (
		answer = "Answer from the Questions page:\n"
		report = "Update from Pandbox, not from the user:\n"
		later  = "\nThe result of the pipeline of main arrives later. Do not poll."
		again  = "\nIt is still open. After the changes call request_merge again."
		fix    = "\nIt does not wait for the user any more. Fix it, push and call request_merge again."
		limit  = "What should clients see when they hit the limit?"
		export = "Keep the CSV export?"
		page   = "https://gitlab.example/p/324"
	)
	type (
		about    = conversation.MessageAbout
		decision = conversation.MessageDecision
		update   = conversation.MessageUpdate
	)
	question := func(text string, decision decision) *about {
		return &about{Card: conversation.MessageCard{Kind: "question", Text: text}, Decision: &decision}
	}
	merge := conversation.MessageCard{Kind: "merge_request", Text: "Retry once", Host: "gitlab", Reference: 4, URL: "https://gitlab.example/4"}
	pull := conversation.MessageCard{Kind: "merge_request", Text: "Retry once", Host: "github", Reference: 4, URL: "https://github.com/team/api/pull/4"}
	unread := pull
	unread.Text = "" // the access was missing from the first read
	hidden := merge
	hidden.Text = ""
	decided := func(decision decision) *about { return &about{Card: merge, Decision: &decision} }
	reported := func(card conversation.MessageCard, update update) *about {
		return &about{Card: card, Update: &update}
	}
	stopped := func(card conversation.MessageCard, reason string) *about {
		return reported(card, update{Type: "stopped_watching", ReasonCode: reason})
	}

	examples := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4540, Range: FeedRange{FromSeq: 4501, ThroughSeq: 4540}, Changes: feedCursor("changes", 4540)}
	for index, example := range []struct {
		name, text string
		about      *about
	}{
		{"choice", answer + "#1 " + limit + " → 2. Slow the answers down", question(limit, decision{Type: "choice", Choice: 2, ChoiceLabel: "Slow the answers down"})},
		{"choice-comment", answer + "#1 " + limit + " → 2. Slow the answers down. Start with new clients.",
			question(limit, decision{Type: "choice", Choice: 2, ChoiceLabel: "Slow the answers down", Comment: "Start with new clients."})},
		{"yes", answer + "#1 " + export + " → yes", question(export, decision{Type: "yes"})},
		{"no-comment", answer + "#1 " + export + " → no. Not this week.", question(export, decision{Type: "no", Comment: "Not this week."})},
		{"own", answer + "#1 " + limit + " → Ask the clients first.", question(limit, decision{Type: "own", Comment: "Ask the clients first."})},
		{"own-yes-no", answer + "#1 " + export + " → Only for admins.", question(export, decision{Type: "own", Comment: "Only for admins."})},
		{"merge-delete", answer + "#1 MR !4 → merged into main, source branch deletion requested. Thanks!" + later,
			decided(decision{Type: "merge", TargetBranch: "main", SourceBranch: "delete", Comment: "Thanks!"})},
		{"merge-keep", answer + "#1 MR !4 → merged into main, source branch kept." + later, decided(decision{Type: "merge", TargetBranch: "main", SourceBranch: "keep"})},
		{"close", answer + "#1 MR !4 → closed without merging. Not needed.", decided(decision{Type: "close", Comment: "Not needed."})},
		{"return", answer + "#1 MR !4 → returned to you: Check the tests." + again, decided(decision{Type: "return", Comment: "Check the tests."})},
		{"return-earlier-commit", answer + "#1 MR !4 → returned to you: The comment was about commit head. A newer commit new-head has since appeared. Check the tests." + again,
			decided(decision{Type: "return", Comment: "Check the tests.", EarlierCommit: true})},
		{"merged", report + "#1 MR !4 → merged into main on GitLab." + later, reported(merge, update{Type: "merged", TargetBranch: "main"})},
		{"merged-github", report + "#1 PR team/api#4 → merged into main on GitHub.\nResults of checks on the merged commit arrive later. Do not poll.",
			reported(pull, update{Type: "merged", TargetBranch: "main"})},
		{"closed", report + "#1 MR !4 → closed without merging on GitLab.", reported(merge, update{Type: "closed"})},
		{"pipeline-success", report + "#1 MR !4 → after the merge, the pipeline of main #324 passed after 26 min. Failed optional jobs: lint. " + page,
			reported(merge, update{Type: "pipeline", TargetBranch: "main", Status: "success", OptionalFailedCount: 1, URL: page})},
		{"pipeline-failed", report + "#1 MR !4 → after the merge, the pipeline of main #324 failed after 26 min. Failed jobs: deploy:v1. " + page +
			"\nIf it is retried within a day, its new result arrives too. Do not poll.",
			reported(merge, update{Type: "pipeline", TargetBranch: "main", Status: "failed", FailedJobs: []string{"deploy:v1"}, FailedJobsCount: 1, URL: page})},
		{"no-pipeline", report + "#1 MR !4 → no pipeline of main appeared within 3 minutes of the merge. Nothing more will be reported.",
			reported(merge, update{Type: "no_pipeline", TargetBranch: "main"})},
		{"failed-many", report + "#1 MR !4 → its pipeline #324 failed after 26 min. Failed jobs: unit 1, unit 2, unit 3, unit 4, unit 5, unit 6, unit 7, unit 8. Failed optional jobs: lint, docs. " + page + fix,
			reported(merge, update{Type: "failed", Status: "failed", FailedJobs: []string{"unit 1", "unit 2", "unit 3"}, FailedJobsCount: 8, OptionalFailedCount: 2, FailedJobsMore: true, URL: page})},
		{"failed-github", report + "#1 PR team/api#4 → its checks failed after 26 min. Failed jobs: unit. https://github.com/team/api/pull/4/checks" + fix,
			reported(pull, update{Type: "failed", Status: "failed", FailedJobs: []string{"unit"}, FailedJobsCount: 1, URL: "https://github.com/team/api/pull/4/checks"})},
		{"canceled", report + "#1 MR !4 → its pipeline #324 was canceled after 26 min. " + page + fix, reported(merge, update{Type: "failed", Status: "canceled", URL: page})},
		{"draft", report + "#1 MR !4 → it is a draft. Mark it as ready and call request_merge again.", reported(merge, update{Type: "draft"})},
		{"stopped-token-cannot-read", report + "#1 PR team/api#4 → The connected GitHub token cannot read this pull request or its checks. Tell the user that a classic token with the repo scope can.",
			stopped(unread, "token_cannot_read")},
		{"stopped-not-connected", report + "#1 MR !4 → GitLab is not connected to Pandbox or rejects its token. Pandbox stopped watching it.", stopped(merge, "not_connected")},
		{"stopped-not-found", report + "#1 MR !4 → Pandbox cannot read it in GitLab and stopped watching it. Check the link and what the connected token can see.",
			stopped(hidden, "not_found")},
		{"stopped-read-failed", report + "#1 MR !4 → Pandbox stopped watching it after 30 failed attempts to read it in GitLab. Tell the user, or call request_merge again later.",
			stopped(merge, "read_failed")},
		{"stopped-decision-unknown", report + "#1 MR !4 → Pandbox lost access to GitLab and stopped watching this merge request. The outcome of the decision is unknown.",
			stopped(merge, "decision_unknown")},
	} {
		seq, when := uint64(4501+index), at(20, index+1)
		source, fallback := FeedShowInput, "Your response to card #1"
		if example.about.Update != nil {
			source, fallback = FeedShowSystem, "Pandbox update for merge request #1"
		}
		data := FeedMessageData{ID: example.name, To: "primary", State: "accepted", Delivery: "steer", Revision: 1, Text: example.text,
			Attachments: []Attachment{}, AcceptedAt: when, QuestionNumber: 1, MessageAbout: example.about}
		examples.Items = append(examples.Items, FeedItem{ID: fmt.Sprintf("m:%s", data.ID), OriginSeq: seq, Rev: seq, Kind: FeedUserMessage,
			At: when, UpdatedAt: when, State: data.State, Visibility: show(source), Data: data, FallbackText: fallback})
	}
	Golden(t, "testdata", "feed_answers.json", examples)
}
