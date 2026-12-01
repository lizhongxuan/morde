package runtimehttp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"morde-runtime/contract"
	"morde-runtime/runtimecore"
)

func outputCaptureQuery() url.Values {
	return url.Values{
		"host_id": {"h1234567"}, "runtime_generation": {"2"}, "runtime_instance_id": {"instance-1"}, "control_version": {"3"},
		"task_id": {"q1234567"}, "lease_version": {"4"}, "owner_id": {"u1234567"}, "authorization_version": {"5"},
		"task_revision": {"6"}, "workspace_id": {"w1234567"}, "workspace_authorization_version": {"7"},
		"workspace_binding_version": {"8"}, "workspace_view_id": {"v" + strings.Repeat("a", 64)},
		"workspace_checkpoint_revision": {"9"}, "step_id": {"s1234567"}, "call_id": {"call-1"}, "stream": {"stdout"}, "offset": {"10"},
	}
}

func TestOutputCapturePageRequestBindsAllIdentityFields(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/runtime/v1/operations/o1234567/output-capture/page?"+outputCaptureQuery().Encode(), nil)
	request.Header.Set(contract.ProtocolHeader, contract.ProtocolVersion)
	page, err := supplementalOutputCapturePageRequest(request, "o1234567")
	if err != nil {
		t.Fatal(err)
	}
	want := contract.SupplementalOutputCapturePageRequest{
		ProtocolVersion: contract.ProtocolVersion,
		HostFence:       contract.HostFence{HostID: "h1234567", RuntimeGeneration: 2, RuntimeInstanceID: "instance-1", ControlVersion: 3},
		TaskID:          "q1234567", LeaseVersion: 4, OperationID: "o1234567", Stream: contract.SupplementalOutputCaptureStdout, Offset: 10,
		Identity: contract.SupplementalOutputCaptureIdentity{
			OwnerID: "u1234567", TaskID: "q1234567", AuthorizationVersion: 5, TaskRevision: 6,
			WorkspaceID: "w1234567", WorkspaceAuthorizationVersion: 7, WorkspaceBindingVersion: 8,
			WorkspaceViewID: "v" + strings.Repeat("a", 64), WorkspaceCheckpointRevision: 9, StepID: "s1234567", CallID: "call-1",
		},
	}
	if page != want {
		t.Fatalf("capture page request = %#v, want %#v", page, want)
	}
}

func TestOutputCapturePageRejectsMalformedOrAmbiguousQuery(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(url.Values)
	}{
		{"missing task", func(q url.Values) { q.Del("task_id") }},
		{"duplicate owner", func(q url.Values) { q.Add("owner_id", "u7654321") }},
		{"unknown parameter", func(q url.Values) { q.Set("extra", "value") }},
		{"zero generation", func(q url.Values) { q.Set("runtime_generation", "0") }},
		{"negative control", func(q url.Values) { q.Set("control_version", "-1") }},
		{"zero lease", func(q url.Values) { q.Set("lease_version", "0") }},
		{"zero authorization", func(q url.Values) { q.Set("authorization_version", "0") }},
		{"negative revision", func(q url.Values) { q.Set("task_revision", "-1") }},
		{"negative workspace authorization", func(q url.Values) { q.Set("workspace_authorization_version", "-1") }},
		{"zero binding", func(q url.Values) { q.Set("workspace_binding_version", "0") }},
		{"negative checkpoint", func(q url.Values) { q.Set("workspace_checkpoint_revision", "-1") }},
		{"negative offset", func(q url.Values) { q.Set("offset", "-1") }},
		{"noncanonical offset", func(q url.Values) { q.Set("offset", "01") }},
		{"overflowing offset", func(q url.Values) { q.Set("offset", "9223372036854775808") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query := outputCaptureQuery()
			tc.mutate(query)
			request := httptest.NewRequest(http.MethodGet, "/?"+query.Encode(), nil)
			if _, err := supplementalOutputCapturePageRequest(request, "o1234567"); !errors.Is(err, runtimecore.ErrInvalidRequest) {
				t.Fatalf("error = %v, want invalid request", err)
			}
		})
	}
}

func TestOutputCaptureRoutesRejectWrongMethodAndInvalidBody(t *testing.T) {
	handler, manager, credential := newHTTPHandler(t, 1)
	defer manager.Close()
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/runtime/v1/operations/o1234567/output-capture/page?" + outputCaptureQuery().Encode(), ""},
		{http.MethodGet, "/runtime/v1/operations/invalid/output-capture/page?" + outputCaptureQuery().Encode(), ""},
		{http.MethodGet, "/runtime/v1/operations/o1234567/output-capture/page?" + outputCaptureQuery().Encode(), "unexpected"},
		{http.MethodGet, "/runtime/v1/operations/o1234567/output-capture/release", ""},
		{http.MethodPost, "/runtime/v1/operations/o1234567/output-capture/release", `{}`},
	} {
		request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+credential)
		request.Header.Set(contract.ProtocolHeader, contract.ProtocolVersion)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		assertError(t, response, http.StatusBadRequest, "invalid_request")
	}
}
