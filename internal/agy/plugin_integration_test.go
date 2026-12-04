package agy_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
	"github.com/longafterx/cpa-agy-relay/internal/plugin"
)

func dispatch(method string, body []byte) ([]byte, error) {
	raw, ok := plugin.Dispatch(&method, body, nil)
	if !ok {
		var env struct {
			Error struct {
				Code       string
				Message    string
				HTTPStatus int `json:"http_status"`
			}
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		return nil, &agy.Error{Code: env.Error.Code, Message: env.Error.Message, HTTPStatus: env.Error.HTTPStatus}
	}
	return raw, nil
}

func forAuth(t *testing.T, authID, home string) ([]string, error) {
	t.Helper()
	request, err := json.Marshal(map[string]any{
		"AuthID": authID, "AuthProvider": agy.ProviderID, "Metadata": map[string]string{"home": home},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatch("model.for_auth", request)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result struct {
			Provider string
			Models   []agy.Model
		}
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Result.Provider != agy.ProviderID {
		t.Fatalf("provider = %q", env.Result.Provider)
	}
	for _, m := range env.Result.Models {
		if m.Name != m.ID {
			t.Fatalf("model %q has Name=%q, want %q", m.ID, m.Name, m.ID)
		}
	}
	var ids []string
	for _, m := range env.Result.Models {
		if m.ID != "agy-relay/default" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

func mustForAuth(t *testing.T, authID, home string) []string {
	t.Helper()
	ids, err := forAuth(t, authID, home)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestModelForAuthReturnsEachAccountsOwnModels(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	b := env.Account(t, "acct-b", true)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","home":"`+a+`"}`)
	env.AuthFile(t, "b.json", `{"type":"agy-relay","home":"`+b+`"}`)

	if got, want := mustForAuth(t, "a", a), []string{"agy-relay/model-a", "agy-relay/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account a: %v, want %v", got, want)
	}
	if got, want := mustForAuth(t, "b", b), []string{"agy-relay/model-b", "agy-relay/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account b: %v, want %v", got, want)
	}
	if got, want := mustForAuth(t, "a", a), []string{"agy-relay/model-a", "agy-relay/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account a again after b: %v, want %v", got, want)
	}
}

func TestModelForAuthFollowsAccountSwitchOfOneAuthID(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	b := env.Account(t, "acct-b", true)
	env.AuthFile(t, "active.json", `{"type":"agy-relay","home":"`+a+`"}`)
	if got := mustForAuth(t, "active", a); !reflect.DeepEqual(got, []string{"agy-relay/model-a", "agy-relay/shared"}) {
		t.Fatalf("before switch: %v", got)
	}
	env.AuthFile(t, "active.json", `{"type":"agy-relay","home":"`+b+`"}`)
	if got := mustForAuth(t, "active", b); !reflect.DeepEqual(got, []string{"agy-relay/model-b", "agy-relay/shared"}) {
		t.Fatalf("after switch: %v", got)
	}
}

func TestModelForAuthWithoutHomeUsesProcessHome(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	env.AuthFile(t, "legacy.json", `{"type":"agy-relay"}`)
	request := `{"AuthID":"legacy","AuthProvider":"agy-relay","Metadata":{"type":"agy-relay"}}`
	raw, err := dispatch("model.for_auth", []byte(request))
	if err != nil || !strings.Contains(string(raw), "agy-relay/model-process") {
		t.Fatalf("unexpected answer %s, %v", raw, err)
	}
}

func TestModelForAuthRejectsInvalidHome(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	if _, err := forAuth(t, "x", filepath.Join(env.Root, "nowhere")); err == nil {
		t.Fatal("a home that does not exist must fail")
	}
}

func TestFailedDiscoveryIsNotRetriedWithinTheBackoff(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	flaky := env.Account(t, "acct-flaky", true)
	env.AuthFile(t, "flaky.json", `{"type":"agy-relay","home":"`+flaky+`"}`)
	for i := 0; i < 3; i++ {
		if _, err := forAuth(t, "flaky", flaky); err == nil {
			t.Fatal("expected failure")
		}
	}
	if calls := env.DiscoveryCalls(t); calls != 1 {
		t.Fatalf("agy ran %d times for 3 failing calls inside the backoff", calls)
	}
}

func TestModelStaticAndRegisterNeverRunDiscovery(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","home":"`+a+`"}`)
	for _, method := range []string{"model.static", "model.register"} {
		raw, err := dispatch(method, nil)
		if err != nil || !strings.Contains(string(raw), "agy-relay/default") {
			t.Fatalf("%s: %s, %v", method, raw, err)
		}
	}
	if calls := env.DiscoveryCalls(t); calls != 0 {
		t.Fatalf("model.static/register started discovery %d times", calls)
	}
	mustForAuth(t, "a", a)
	raw, _ := dispatch("model.static", nil)
	if !strings.Contains(string(raw), "agy-relay/model-a") {
		t.Fatalf("static does not serve the cached catalog: %s", raw)
	}
}

func TestCountTokensNeverRunsDiscovery(t *testing.T) {
	env := agy.NewDiscoveryFixture(t)
	body := []byte(`{"AuthID":"a","Model":"agy-relay/model-a","Payload":"` + base64.StdEncoding.EncodeToString([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)) + `"}`)
	if _, err := dispatch("executor.count_tokens", body); err != nil {
		t.Fatal(err)
	}
	if calls := env.DiscoveryCalls(t); calls != 0 {
		t.Fatalf("count_tokens started agy %d times", calls)
	}
}

func TestMCPNativeRoundTrip(t *testing.T) {
	agy.ExerciseMCPRoundTrip(t, func(body []byte) {
		req := testSchedulerRequest{
			Providers: []string{agy.ProviderID},
			Candidates: []testCandidate{
				{ID: "wrong", Provider: agy.ProviderID},
				{ID: "account", Provider: agy.ProviderID},
			},
		}
		req.Options.Headers = interceptHeaders(t, body)
		pick, err := schedule(t, req)
		if err != nil || !pick.Handled || pick.AuthID != "account" {
			t.Fatalf("MCP affinity: %+v, %v", pick, err)
		}
	})
}

type testCandidate struct {
	ID, Provider string
	Priority     int
	Attributes   map[string]string
}
type testSchedulerRequest struct {
	Providers  []string
	Candidates []testCandidate
	Options    struct{ Headers http.Header }
}

func interceptHeaders(t *testing.T, body []byte) http.Header {
	t.Helper()
	request, err := json.Marshal(map[string][]byte{"Body": body})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatch("request.intercept_before", request)
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Result struct{ Headers http.Header } }
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env.Result.Headers
}

type selection struct {
	Handled bool
	AuthID  string
}

func schedule(t *testing.T, req testSchedulerRequest) (selection, error) {
	t.Helper()
	request, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatch("scheduler.pick", request)
	if err != nil {
		return selection{}, err
	}
	var env struct{ Result selection }
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env.Result, nil
}

func TestConversationSchedulerOnlyOverridesNativeRequests(t *testing.T) {
	owner := agy.SessionHome(t.TempDir())
	id := agy.SignedTestConversation(t, owner)
	pickReq := testSchedulerRequest{Providers: []string{"  AGY-RELAY "}, Candidates: []testCandidate{
		{ID: "second", Provider: "agy-relay", Priority: 10, Attributes: map[string]string{agy.SessionHomeAttribute: agy.SessionHome(t.TempDir())}},
		{ID: "original", Provider: "agy-relay", Priority: 0, Attributes: map[string]string{agy.SessionHomeAttribute: owner}},
		{ID: "duplicate-home", Provider: "agy-relay", Priority: -1, Attributes: map[string]string{agy.SessionHomeAttribute: owner}},
		{ID: "foreign", Provider: "openai", Priority: 20, Attributes: map[string]string{agy.SessionHomeAttribute: "foreign"}},
	}}

	if pick, err := schedule(t, pickReq); err != nil || pick.Handled {
		t.Fatalf("new chats must be left to CLIProxyAPI: %+v, %v", pick, err)
	}
	// Verify the body-to-scheduler path, and ensure the owner beats higher priorities.
	pickReq.Options.Headers = interceptHeaders(t, []byte(`{"conversation_id":"`+id+`"}`))
	if pick, err := schedule(t, pickReq); err != nil || pick.AuthID != "original" {
		t.Fatalf("resume selected %+v, error %v", pick, err)
	}
	pickReq.Candidates = pickReq.Candidates[:1]
	if _, err := schedule(t, pickReq); agy.AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("unavailable original should return a conflict: %v", err)
	}
	pickReq.Options.Headers.Set("X-AGY-Continue-On-Another-Account", "true")
	if pick, err := schedule(t, pickReq); err != nil || pick.AuthID != "second" {
		t.Fatalf("handoff selected %+v, error %v", pick, err)
	}
	pickReq.Candidates[0].Attributes[agy.SessionHomeAttribute] = owner
	if _, err := schedule(t, pickReq); agy.AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("same-home duplicate should not count as an alternate: %v", err)
	}
	pickReq.Providers = []string{"openai"}
	if pick, err := schedule(t, pickReq); err != nil || pick.Handled {
		t.Fatalf("unrelated providers must not be affected: %+v, %v", pick, err)
	}
}
