package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/mark3labs/mcp-go/mcp"
)

// callUpdateForm runs updateForm against a backend whose GET /forms/42 answers
// getResp and returns the PUT body (nil if no PUT was sent) and the tool result.
func callUpdateForm(t *testing.T, getResp string, args map[string]any) (map[string]any, *mcp.CallToolResult) {
	t.Helper()
	var putBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/forms/42" {
			t.Errorf("%s path = %q, want /forms/42", r.Method, r.URL.Path)
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, getResp)
		case http.MethodPut:
			if err := json.NewDecoder(r.Body).Decode(&putBody); err != nil {
				t.Errorf("decode PUT body: %v", err)
			}
			_, _ = io.WriteString(w, `{"data":{}}`)
		}
	}))
	defer srv.Close()
	c := apiclient.New(srv.URL, "WS", func() (string, error) { return "t", nil }, false)

	var op Operation
	for _, o := range allOps() {
		if o.Name == "updateForm" {
			op = o
		}
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := makeHandler(c, op)(context.Background(), req)
	if err != nil {
		t.Fatalf("call failed: %v", err)
	}
	return putBody, res
}

// currentForm mirrors the raw row GET /forms/{formId} returns: column fields at the
// top level of data, the rest of the stored request body nested under data.form.
const currentForm = `{"data":{
	"id":42,"title":"Old","parentId":7,"ref":"child","color":"#445566","picture":null,
	"pictureObject":{"img":"data:image/png;base64,AA","width":10,"height":20},"description":"old",
	"form":{
		"title":"Old","ref":"child","color":"#445566","description":"old",
		"sections":[{"title":"Old section","content":[]}],
		"settings":{"hideAfterSend":true},"tags":["a","b"],
		"valencyRules":{"maxParents":1},
		"actorVerification":{"rules":[{"signers":[{"userId":5,"type":"user"}]}]},
		"accountsSorting":"name"
	}}}`

// TestUpdateFormPreservesFields guards against updateForm wiping what the caller
// omits: PUT /forms/{formId} is a full replace, so omitted fields must be carried
// over from the current form, while title/sections come from the call.
func TestUpdateFormPreservesFields(t *testing.T) {
	got, res := callUpdateForm(t, currentForm, map[string]any{
		"formId": float64(42), "title": "New", "sections": []any{},
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	// Exact match: a null picture is not sent (the PUT schema rejects it).
	want := map[string]any{
		"title": "New", "sections": []any{},
		"parentId": float64(7), "ref": "child", "color": "#445566", "description": "old",
		"pictureObject":     map[string]any{"img": "data:image/png;base64,AA", "width": float64(10), "height": float64(20)},
		"settings":          map[string]any{"hideAfterSend": true},
		"tags":              []any{"a", "b"},
		"valencyRules":      map[string]any{"maxParents": float64(1)},
		"actorVerification": map[string]any{"rules": []any{map[string]any{"signers": []any{map[string]any{"userId": float64(5), "type": "user"}}}}},
		"accountsSorting":   "name",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("PUT body =\n%v\nwant\n%v", got, want)
	}
}

// TestUpdateFormExplicitArgsWin: passed fields override the stored ones, including
// an explicit null / empty value used to clear a field.
func TestUpdateFormExplicitArgsWin(t *testing.T) {
	got, res := callUpdateForm(t, currentForm, map[string]any{
		"formId": float64(42), "title": "New", "sections": []any{},
		"description": "new", "tags": []any{}, "parentId": nil, "settings": map[string]any{"hideAfterSend": false},
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	want := map[string]any{
		"description": "new", "tags": []any{}, "parentId": nil, "settings": map[string]any{"hideAfterSend": false},
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || !reflect.DeepEqual(g, v) {
			t.Errorf("PUT body %s = %v (present %v), want %v", k, g, ok, v)
		}
	}
}

// TestUpdateFormAbortsWithoutCurrentForm: if the current form cannot be read, the
// PUT must not go out, since it would wipe the omitted fields.
func TestUpdateFormAbortsWithoutCurrentForm(t *testing.T) {
	got, res := callUpdateForm(t, `{}`, map[string]any{
		"formId": float64(42), "title": "New", "sections": []any{},
	})
	if !res.IsError || got != nil {
		t.Errorf("want a tool error and no PUT, got IsError=%v PUT=%v", res.IsError, got)
	}
}
