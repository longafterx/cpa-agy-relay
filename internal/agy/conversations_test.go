package agy

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func setTestConversationConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func TestPrepareExecutionPinsOrReplaysConversation(t *testing.T) {
	setTestConversationConfig(t)
	owner, alternate := t.TempDir(), t.TempDir()
	ref := conversationRef{NativeID: "native-session", Home: SessionHome(owner), Managed: true}
	id := ref.clientID()
	req := Request{
		Model:        "agy-relay/default",
		AuthID:       "alice@example.invalid.json",
		AuthMetadata: map[string]any{"home": owner},
		Payload: []byte(`{"conversation_id":"` + id + `","messages":[
			{"role":"user","content":"Earlier question"},
			{"role":"assistant","content":"Earlier answer"},
			{"role":"user","content":"Next turn"}
		]}`),
	}
	run, err := prepareExecution(req)
	if err == nil {
		defer endACPWork()
	}
	if err != nil || run.opts.ConversationID != "native-session" || testACPPrompt(t, run) != "Next turn" {
		t.Fatalf("resume should send just the new turn and native ID: %+v, %v", run, err)
	}
	req.AuthMetadata["home"] = alternate
	if _, err := prepareExecution(req); AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("executor must enforce affinity even if the scheduler is bypassed: %v", err)
	}
	req.Headers = make(http.Header)
	req.Headers.Set(handoffHeader, "true")
	run, err = prepareExecution(req)
	if err == nil {
		defer endACPWork()
	}
	if err != nil || run.opts.ConversationID != "" || !strings.Contains(testACPPrompt(t, run), "Earlier question") || !strings.Contains(testACPPrompt(t, run), "Earlier answer") || !strings.Contains(testACPPrompt(t, run), "Next turn") {
		t.Fatalf("handoff should clear the native ID and keep the transcript: %+v, %v", run, err)
	}
	req.AuthMetadata["home"] = owner
	if _, err := prepareExecution(req); AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("executor must not hand off to the original home: %v", err)
	}
	req.AuthMetadata["home"] = alternate
	req.Payload = []byte(`{"conversation_id":"` + id + `","messages":[{"role":"user","content":"Next turn"}]}`)
	if _, err := prepareExecution(req); AsError(err).HTTPStatus != http.StatusBadRequest {
		t.Fatalf("handoff without past context must fail: %v", err)
	}
	req.Payload = []byte(`{"conversation_id":"` + id + `","agy_replay_summary":"Prior chat summary","messages":[{"role":"user","content":"Next turn"}]}`)
	run, err = prepareExecution(req)
	if err == nil {
		defer endACPWork()
	}
	if err != nil || run.opts.ConversationID != "" || !strings.Contains(testACPPrompt(t, run), "Prior chat summary") {
		t.Fatalf("handoff may replay a supplied summary: %+v, %v", run, err)
	}
}

func testACPPrompt(t *testing.T, run agyExecution) string {
	t.Helper()
	body, err := decodeChatRequest(run.req.Payload)
	if err != nil {
		t.Fatal(err)
	}
	blocks, paths, err := buildACPBlocks(body, run.opts, run.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMediaRefs(paths)
	return blocks[0]["text"].(string)
}

func TestManagedSessionCannotResumeThroughDefaultHomeFallback(t *testing.T) {
	setTestConversationConfig(t)
	ref := conversationRef{NativeID: "native-session", Home: SessionHome(""), Managed: true}
	dest := conversationRef{Home: ref.Home}
	if _, _, err := resolveConversation(ref.clientID(), nil, dest); AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("disabled managed credentials must not be bypassed via direct routing: %v", err)
	}
	ref.Managed = false
	if id, _, err := resolveConversation(ref.clientID(), nil, dest); err != nil || id != ref.NativeID {
		t.Fatalf("normal default-HOME resumes must work: %q, %v", id, err)
	}
}

func TestInvalidConversationIDFailsClosed(t *testing.T) {
	setTestConversationConfig(t)
	ref := conversationRef{NativeID: "native-session", Home: SessionHome(filepath.Join(t.TempDir(), "private@example.invalid"))}
	id := ref.clientID()
	if !strings.HasPrefix(id, conversationPrefix) {
		t.Fatalf("expected signed ID, got %q", id)
	}
	replacement := byte('A')
	if id[len(conversationPrefix)] == replacement {
		replacement = 'B'
	}
	tampered := conversationPrefix + string(replacement) + id[len(conversationPrefix)+1:]
	if _, _, err := resolveConversation(tampered, nil, ref); AsError(err).HTTPStatus != http.StatusBadRequest {
		t.Fatalf("modified ID must fail closed: %v", err)
	}
}

func SignedTestConversation(t *testing.T, home string) string {
	t.Helper()
	setTestConversationConfig(t)
	ref := conversationRef{NativeID: "native-session", Home: home, Managed: true}
	return ref.clientID()
}
