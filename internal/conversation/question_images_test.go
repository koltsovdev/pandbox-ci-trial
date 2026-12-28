package conversation

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func imageQuestion(paths ...string) map[string]any {
	args := questionArguments(nil)
	var images []map[string]string
	for i, path := range paths {
		images = append(images, map[string]string{"path": path, "caption": fmt.Sprintf("View %d", i+1)})
	}
	args["images"] = images
	return args
}

func questionImageRoom(t *testing.T, files chatFileStore) (questionRooms, *harness) {
	t.Helper()
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	id := room.executionOf(Primary)
	room.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.processes[id].record.RuntimeIncarnation = "runtime"
	})
	room.service.SetChatFileExports(files, nil)
	return rs, room
}

func questionPNG(t *testing.T) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestQuestionImageSurvivesReplayAndAnswer(t *testing.T) {
	original := questionPNG(t)
	files := &chatFileWorkspace{incarnation: "runtime", source: string(original), copies: map[string]string{}}
	rs, room := questionImageRoom(t, files)
	id := room.executionOf(Primary)
	// Hold the cursor before the request, then replay the same journal entry.
	room.executions.push(id, "stdout", "{")
	args := imageQuestion("private/mock.txt")
	if got := room.callQuestions("ask", questionAskRequest, args); !got.OK {
		t.Fatal(got)
	}
	files.edit(func() { files.source = "replacement" })
	room.service.SetChatFileExports(chatFileReaderFunc(func(context.Context, string, string, string, string, int64) ([]byte, error) {
		t.Error("read a source again for a saved decision")
		return nil, appRuntime.ErrFileNotFound
	}), nil)
	room.pushQuestions(id, "ask", questionAskRequest, args)
	room.eventually("answered twice", func() bool { return len(room.executions.process(id).replies) == 2 })
	rs.restart(nil)
	room.eventually("journal replay", func() bool { return len(room.executions.process(id).replies) >= 3 })
	for _, reply := range room.executions.process(id).replies {
		if !reply.OK {
			t.Fatalf("replayed decision: %+v", reply)
		}
	}
	room.service.SetChatFileExports(files, nil)
	room.wantQuestions("1 open")
	if len(room.eventsOf(EventAgentFileExport)) != 0 || len(room.eventsOf(EventUserQuestion)) != 1 {
		t.Fatal("unexpected export or duplicate question")
	}
	download := func(owner string, number int64, index int) error {
		kind, data, err := room.service.ReadQuestionImage(t.Context(), owner, room.pair.ID, number, index)
		if err == nil && (kind != "image/png" || !bytes.Equal(data, original)) || err != nil && data != nil {
			t.Fatalf("download = %q, %d bytes, %v", kind, len(data), err)
		}
		return err
	}
	for _, err := range []error{download("other", 1, 0), download("owner", 2, 0), download("owner", 1, -1), download("owner", 1, 1)} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("unavailable image = %v", err)
		}
	}
	for _, open := range []bool{true, false} {
		if !open {
			if _, err := room.answer("answer", 1, 1, ""); err != nil {
				t.Fatal(err)
			}
		}
		list, err := room.service.Questions(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		cards := list.Open
		if !open {
			cards = list.Closed
		}
		if len(cards) != 1 || len(cards[0].Images) != 1 {
			t.Fatalf("cards = %+v", cards)
		}
		item := cards[0].Images[0]
		wire, err := json.Marshal(list)
		want := fmt.Sprintf(`"images":[{"caption":"View 1","type":"image/png","width":4,"height":3,"size":%d}]`, len(original))
		if err != nil || !bytes.Contains(wire, []byte(want)) || strings.Contains(string(wire), "private/") || len(item.SHA256) != 64 || strings.Contains(string(wire), item.SHA256) {
			t.Fatalf("wire = %s, %v", wire, err)
		}
		if err := download("owner", 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	files.edit(func() {
		for name := range files.copies {
			files.copies[name] = strings.Repeat("x", len(original))
		}
	})
	if err := download("owner", 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("changed copy = %v", err)
	}
	files.edit(func() { clear(files.copies) })
	if err := download("owner", 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing copy = %v", err)
	}
}

func TestQuestionImageReplayAfterFailedSave(t *testing.T) {
	files := &chatFileWorkspace{incarnation: "runtime", source: string(questionPNG(t)), copies: map[string]string{}}
	rs, room := questionImageRoom(t, files)
	id := room.executionOf(Primary)
	room.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(c Conversation) bool { return len(c.Questions) > 0 }
	})
	room.pushQuestions(id, "ask", questionAskRequest, imageQuestion("view"))
	room.eventually("question in memory", func() bool {
		var decided bool
		room.onRunner(func(r *runner) { decided = len(r.conv.Questions) == 1 })
		return decided
	})
	rs.service.Close()
	room.wantQuestions()
	if len(room.executions.process(id).replies) != 0 || len(room.eventsOf(EventUserQuestion)) != 0 {
		t.Fatal("unsaved question was acknowledged or published")
	}
	room.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	rs.service = rs.newService()
	rs.service.SetChatFileExports(files, nil)
	if err := rs.service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := room.reply(id, "ask"); !got.OK {
		t.Fatal(got)
	}
	if len(room.stored().Questions) != 1 || len(room.eventsOf(EventUserQuestion)) != 1 {
		t.Fatal("recovery did not publish exactly one question")
	}
}

// The caller supplies the source bytes and can suspend an upload.
type questionFiles struct {
	chatFileReaderFunc
	upload func(context.Context) error
}

func (f questionFiles) UploadFile(ctx context.Context, _, _, name string, _ []byte) (string, error) {
	if f.upload != nil {
		return name, f.upload(ctx)
	}
	return name, nil
}

func TestQuestionImageFormatsAndLimits(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 4, 3))
	var jpg, animation bytes.Buffer
	if err := jpeg.Encode(&jpg, frame, nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&animation, frame, nil); err != nil {
		t.Fatal(err)
	}
	webp, err := base64.StdEncoding.DecodeString("UklGRlwAAABXRUJQVlA4WAoAAAAQAAAAAwAAAgAAQUxQSA0AAAAA//8AAP//AAD//wAAAFZQOCAoAAAAcAEAnQEqBAADAAFAJiWMAnQBQAAA/vDW7h3eU7y0Rfn+NWsEfP38AA==")
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, session.MaxUploadBytes+1)
	pngData := questionPNG(t)
	copy(big, pngData)
	sources := map[string][]byte{
		"jpeg": jpg.Bytes(), "gif": animation.Bytes(), "webp": webp, "png": pngData,
		"bad.png": []byte("<svg/>"), "large": big[:session.MaxUploadBytes], "over": big,
		"header.png": pngData[:33],
	}
	for _, name := range []string{"jpeg", "gif", "webp", "png"} {
		data := sources[name]
		sources[name+"-short"] = data[:len(data)-1]
		sources[name+"-extra"] = append(bytes.Clone(data), 1, 2, 3)
	}
	// End markers inside a JPEG comment or GIF extension do not finish the image.
	sources["jpeg-short"] = bytes.Join([][]byte{jpg.Bytes()[:2], {0xff, 0xfe, 0, 4, 0xff, 0xd9}, sources["jpeg-short"][2:]}, nil)
	sources["gif-short"] = append(bytes.Clone(sources["gif-short"]), 0x21, 0xfe, 2, 0, 0x3b, 0)
	_, room := questionImageRoom(t, questionFiles{chatFileReaderFunc: func(_ context.Context, _, _, _, path string, _ int64) ([]byte, error) {
		if path == "changed" {
			return nil, fmt.Errorf("read: %w", appRuntime.ErrFileChanged)
		}
		if data, ok := sources[path]; ok {
			return data, nil
		}
		return nil, appRuntime.ErrFileNotFound
	}})
	for _, tc := range []struct {
		paths []string
		want  string
	}{
		{[]string{"jpeg", "bad.png"}, "Image 2: Use a PNG"},
		{[]string{"missing"}, "Image 1: The path does not name an available file in /workspace."},
		{[]string{"jpeg", "changed"}, "Image 2: The path does not name an available file in /workspace."},
		{[]string{"over"}, "Image 1: The limit"},
		{[]string{"large", "large", "jpeg", "large"}, "Image 4: The limit"},
	} {
		got := room.callQuestions(tc.want, questionAskRequest, imageQuestion(tc.paths...))
		if got.OK || got.Code != "invalid_question" || !strings.Contains(got.Message, tc.want) {
			t.Fatalf("%v: %+v", tc.paths, got)
		}
		room.wantQuestions()
	}
	for _, name := range []string{"header.png", "jpeg-short", "gif-short", "webp-short", "png-short"} {
		got := room.callQuestions(name, questionAskRequest, imageQuestion("jpeg", name))
		if got.OK || got.Code != "invalid_question" || got.Message != "No question was created. Image 2: The image file is incomplete." {
			t.Fatalf("%s: %+v", name, got)
		}
		room.wantQuestions()
	}
	if got := room.callQuestions("formats", questionAskRequest, imageQuestion("jpeg", "gif", "webp", "png")); !got.OK {
		t.Fatal(got)
	}
	for i, kind := range []string{"image/jpeg", "image/gif", "image/webp", "image/png"} {
		item := room.stored().Questions[0].Images[i]
		if item.Type != kind || item.Width != 4 || item.Height != 3 {
			t.Fatalf("image %d = %+v", i, item)
		}
	}
	if got := room.callQuestions("trailing bytes", questionAskRequest, imageQuestion("jpeg-extra", "gif-extra", "webp-extra", "png-extra")); !got.OK {
		t.Fatal(got)
	}
	if got := room.callQuestions("at limit", questionAskRequest, imageQuestion("large", "large", "large")); !got.OK {
		t.Fatal(got)
	}
}

func TestQuestionImageFailures(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	var logs lockedBuffer
	rs.useLogger(&logs)
	room := rs.running("room")
	id := room.executionOf(Primary)
	room.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.processes[id].record.RuntimeIncarnation = "runtime"
		f.lookupFails = 1
	})
	data := questionPNG(t)
	files := questionFiles{chatFileReaderFunc: func(_ context.Context, _, _, _, path string, _ int64) ([]byte, error) {
		switch path {
		case "private/read":
			return nil, fmt.Errorf("read %s: %w", path, context.DeadlineExceeded)
		case "private/stale":
			return nil, appRuntime.ErrSandboxIdentityMismatch
		}
		return data, nil
	}}
	room.service.SetChatFileExports(files, nil)
	check := func(key, code string, paths ...string) {
		t.Helper()
		got := room.callQuestions(key, questionAskRequest, imageQuestion(paths...))
		if got.OK || got.Code != code || strings.Contains(got.Message, "Try again later.") != (code == "export_unavailable") {
			t.Fatalf("%s: %+v", key, got)
		}
		if code == "stale_process" && (!strings.Contains(got.Message, "Image 1:") || !strings.Contains(got.Message, "The agent process or its sandbox was replaced.")) {
			t.Fatalf("stale image: %+v", got)
		}
		room.wantQuestions()
	}
	check("lookup", "export_unavailable", "private/file")
	check("read", "export_unavailable", "private/file", "private/read")
	check("stale", "stale_process", "private/stale")
	files.upload = func(context.Context) error { return errors.New("upload private/file (View 1)") }
	room.service.SetChatFileExports(files, nil)
	check("upload", "export_unavailable", "private/file")

	if strings.Contains(logs.String(), "private/") || strings.Contains(logs.String(), "View 1") {
		t.Fatal("image path or caption in log")
	}
	var numbers []int
	for _, record := range logs.records(t) {
		if record["image_number"] != nil {
			if record["level"] != "WARN" || record["conversation_id"] != room.pair.ID || record["error"] == nil {
				t.Fatalf("image log = %v", record)
			}
			numbers = append(numbers, int(record["image_number"].(float64)))
		}
	}
	if !slices.Equal(numbers, []int{1, 2, 1, 1}) {
		t.Fatalf("image warnings = %v", numbers)
	}
}

func TestQuestionImageLimitFreedAfterPreparation(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	var logs lockedBuffer
	rs.useLogger(&logs)
	room := rs.running("room")
	for i := range openQuestionLimit {
		room.ask(fmt.Sprintf("open-%d", i))
	}
	form, reason := readQuestionForm(encodeArguments(t, imageQuestion("view.png")))
	if reason != "" {
		t.Fatal(reason)
	}
	q := questionRequestEvent{PeerRequestID: "with-image", DeadlineAt: room.clock.Now().Add(30 * time.Second), form: form}
	agent := room.stored().View(Primary)
	prep := questionImagePreparation{role: Primary, generation: agent.Generation, executionID: agent.ExecutionID, sequence: agent.Cursor + 1, request: &q}
	if !room.runner().prepareQuestionImages(t.Context(), prep) || q.refusal.Code != "" || len(q.images) != 0 {
		t.Fatal("expected image preparation to be skipped at the question limit")
	}

	if _, err := room.answer("answer", 1, 1, ""); err != nil {
		t.Fatal(err)
	}
	var got execution.PeerDecision
	room.onRunner(func(r *runner) { got = r.askQuestion(Primary, &q) })
	if got.OK || got.Code != "export_unavailable" || !strings.Contains(got.Message, "Try again later.") {
		t.Fatalf("skipped preparation: %+v", got)
	}
	if strings.Contains(logs.String(), "conversation could not prepare a question image") {
		t.Fatal("skipped preparation reported an image failure")
	}
}

func TestQuestionImageRechecksExecutionAndDeadline(t *testing.T) {
	data := questionPNG(t)
	_, room := questionImageRoom(t, nil)
	id := room.executionOf(Primary)
	files := questionFiles{
		chatFileReaderFunc: func(context.Context, string, string, string, string, int64) ([]byte, error) { return data, nil },
		upload: func(context.Context) error {
			room.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.processes[id].record.RuntimeIncarnation = "replacement"
			})
			return nil
		},
	}
	room.service.SetChatFileExports(files, nil)
	if got := room.callQuestions("changed", questionAskRequest, imageQuestion("file")); got.OK || got.Code != "stale_process" || !strings.Contains(got.Message, "after copying") {
		t.Fatal(got)
	}
	files.upload = func(context.Context) error { room.clock.Add(31 * time.Second); return nil }
	room.service.SetChatFileExports(files, nil)
	before := room.clock.Now()
	room.pushQuestions(id, "expired", questionAskRequest, imageQuestion("file"))
	room.eventually("deadline passed", func() bool { return room.clock.Now().After(before) })
	room.ask("next")
	room.wantQuestions("1 open")
	if len(room.stored().Questions[0].Images) != 0 {
		t.Fatal("expired request accepted")
	}
}

func TestQuestionImageStopDuringUpload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	data := questionPNG(t)
	_, room := questionImageRoom(t, questionFiles{
		chatFileReaderFunc: func(context.Context, string, string, string, string, int64) ([]byte, error) { return data, nil },
		upload: func(ctx context.Context) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	id := room.executionOf(Primary)
	room.pushQuestions(id, "ask", questionAskRequest, imageQuestion("file"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := room.service.Stop(ctx, "owner", room.pair.ID)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	room.eventually("stopped", func() bool { return room.stored().Status.Terminal() })
	room.wantQuestions()
	if len(room.eventsOf(EventUserQuestion)) != 0 {
		t.Fatal("published a question during stop")
	}
}

func TestQuestionImagesShareOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := questionPNG(t)
		_, room := questionImageRoom(t, questionFiles{
			chatFileReaderFunc: func(ctx context.Context, _, _, _, _ string, _ int64) ([]byte, error) {
				select {
				case <-time.After(5 * time.Second):
					return data, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			upload: func(ctx context.Context) error {
				select {
				case <-time.After(6 * time.Second):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		})
		id := room.executionOf(Primary)
		room.pushQuestions(id, "slow", questionAskRequest, imageQuestion("a", "b"))
		time.Sleep(questionImagesTimeout + time.Millisecond)
		got := room.reply(id, "slow")
		if got.OK || got.Code != "export_unavailable" || !strings.Contains(got.Message, "Image 2:") {
			t.Fatalf("late copy: %+v", got)
		}
		room.wantQuestions()
		room.ask("next")
	})
}
