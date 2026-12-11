package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pushMock is a minimal pong for pushGraph: a layer with fixed node and edge
// rows (first page only), actor creation, mass_links and manage-layer calls
// whose response carries nodesMap the way graphLayers.js returns it.
type pushMock struct {
	layerNodes, layerEdges string // JSON arrays served on the first page
	nodeReads              int
	manage                 [][]manageLayerItem
	writes                 int // every POST/PUT
}

func (m *pushMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	created, nextLa := 0, 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			m.writes++
		}
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/graph_layers/paginated/"):
			rows := "[]"
			if r.URL.Query().Get("offset") == "0" {
				if r.URL.Query().Get("type") == "edges" {
					rows = m.layerEdges
				} else {
					m.nodeReads++
					rows = m.layerNodes
				}
			}
			_, _ = w.Write([]byte(`{"data":` + rows + `}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/actor/"):
			created++
			_, _ = fmt.Fprintf(w, `{"data":{"id":"aaaaaaaa-aaaa-aaaa-aaaa-%012d","formId":5}}`, created)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/actors/"):
			var items []manageLayerItem
			_ = json.Unmarshal(b, &items)
			m.manage = append(m.manage, items)
			var nodes []string
			for _, it := range items {
				if it.Action == "create" && it.Data.Type == "node" {
					nextLa++
					nodes = append(nodes, fmt.Sprintf(`{"laId":%d,"actorId":%q}`, nextLa, it.Data.ID))
				}
			}
			_, _ = w.Write([]byte(`{"data":{"nodesMap":[` + strings.Join(nodes, ",") + `],"edgesMap":[]}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/forms/"):
			_, _ = w.Write([]byte(`{"data":{"form":{"sections":[]}}}`))
		case strings.Contains(r.URL.Path, "/edge_types/"):
			_, _ = w.Write([]byte(`{"data":[{"id":612,"name":"hierarchy"}]}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/mass_links/"):
			_, _ = w.Write([]byte(`{"data":[{"error":false,"data":{"id":"bbbbbbbb-bbbb-bbbb-bbbb-000000000001"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (m *pushMock) edgeItems() []manageLayerItem {
	var out []manageLayerItem
	for _, batch := range m.manage {
		for _, it := range batch {
			if it.Data.Type == "edge" {
				out = append(out, it)
			}
		}
	}
	return out
}

// The laIds of nodes placed by the push come from the manage response: the edge
// is placed with them even when a re-read of the layer would not show the new
// nodes yet, and the layer is not read a second time.
func TestPushGraphPlacesEdgesWithLaIDsFromManageResponse(t *testing.T) {
	const layer = "44444444-4444-4444-4444-444444444444"
	m := &pushMock{layerNodes: "[]", layerEdges: "[]"}
	srv := m.server(t)

	g := GraphFile{LayerID: layer, Actors: []GraphActor{{ID: "a", Title: "A", FormID: 5}, {ID: "b", Title: "B", FormID: 5}},
		Edges: []GraphEdge{{Source: "a", Target: "b"}}}
	res, err := newGraphSyncer(srv.URL, "t", "ws-push-nodesmap").pushGraph(context.Background(), g, layer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	edges := m.edgeItems()
	if len(edges) != 1 || edges[0].Data.LaIDSrc != 101 || edges[0].Data.LaIDTgt != 102 {
		t.Fatalf("edge placements = %+v, want one with laIdSource 101, laIdTarget 102", edges)
	}
	if res.EdgesCreated != 1 || res.EdgesNotPlaced != 0 || len(res.Warnings) != 0 {
		t.Errorf("result = created %d, notPlaced %d, warnings %v", res.EdgesCreated, res.EdgesNotPlaced, res.Warnings)
	}
	if m.nodeReads != 1 {
		t.Errorf("layer nodes read %d times, want 1 (no re-read when nodesMap has every laId)", m.nodeReads)
	}
}

// An edge whose endpoint is not placed on the layer is linked but cannot be
// drawn: the result counts it and names it in warnings instead of only logging.
func TestPushGraphReportsEdgesItCouldNotPlace(t *testing.T) {
	const layer = "55555555-5555-5555-5555-555555555555"
	const offLayer = "66666666-6666-6666-6666-666666666666"
	m := &pushMock{layerNodes: "[]", layerEdges: "[]"}
	srv := m.server(t)

	g := GraphFile{LayerID: layer, Actors: []GraphActor{{ID: "a", Title: "A", FormID: 5}},
		Edges: []GraphEdge{{Source: "a", Target: offLayer}}}
	res, err := newGraphSyncer(srv.URL, "t", "ws-push-notplaced").pushGraph(context.Background(), g, layer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	if res.EdgesNotPlaced != 1 || res.EdgesCreated != 0 {
		t.Errorf("notPlaced = %d, created = %d; want 1, 0", res.EdgesNotPlaced, res.EdgesCreated)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], offLayer) || !strings.Contains(res.Warnings[0], "not drawn") {
		t.Errorf("warnings = %v, want one naming %s", res.Warnings, offLayer)
	}
	if n := len(m.edgeItems()); n != 0 {
		t.Errorf("%d edge placement(s) sent without both laIds", n)
	}
}

// A full-sync file without an `edges:` key must not remove the layer's edges:
// the push is refused before any write.
func TestPushGraphRefusesFileWithoutEdgesKeyOverLayerEdges(t *testing.T) {
	const layer = "77777777-7777-7777-7777-777777777777"
	const actor = "88888888-8888-8888-8888-888888888888"
	m := &pushMock{
		layerNodes: `[{"id":"` + actor + `","laId":7}]`,
		layerEdges: `[{"id":"e1","source":"` + actor + `","target":"` + actor + `","laId":9}]`,
	}
	srv := m.server(t)

	g, err := parseGraphFile([]byte("layerId: " + layer + "\nactors:\n  - id: " + actor + "\n    title: A\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = newGraphSyncer(srv.URL, "t", "ws-push-noedges").pushGraph(context.Background(), g, layer)
	if err == nil || !strings.Contains(err.Error(), "no `edges:` key") || !strings.Contains(err.Error(), "Nothing was changed") ||
		!strings.Contains(err.Error(), "action: update") {
		t.Fatalf("err = %v, want a refusal about the missing edges key", err)
	}
	if m.writes != 0 {
		t.Errorf("%d write request(s) sent before the refusal", m.writes)
	}
}

func TestParseGraphFileKeys(t *testing.T) {
	g, err := parseGraphFile([]byte("layerId: L\nactors: []\n"))
	if err != nil || !g.noEdgesKey {
		t.Errorf("no edges key: noEdgesKey = %v, err = %v; want true, nil", g.noEdgesKey, err)
	}
	g, err = parseGraphFile([]byte("layerId: L\nactors: []\nedges: []\n"))
	if err != nil || g.noEdgesKey {
		t.Errorf("edges: []: noEdgesKey = %v, err = %v; want false, nil", g.noEdgesKey, err)
	}
	for _, raw := range []string{"", "# only a comment\n"} {
		if _, err := parseGraphFile([]byte(raw)); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("file %q: err = %v, want an empty-file refusal", raw, err)
		}
	}
	g, err = parseGraphFile([]byte("layerId: L\nactors: []\nedges: []\nsim:\n  steps: 3\n"))
	if err != nil {
		t.Errorf("sim: section must be ignored, got %v", err)
	}
	_, err = parseGraphFile([]byte("layerId: L\nactors: []\nlinks:\n  - {source: a, target: b}\n"))
	if err == nil || !strings.Contains(err.Error(), "links") || !strings.Contains(err.Error(), "rename it to `edges:`") {
		t.Errorf("links: key: err = %v, want a refusal naming links", err)
	}
}

// A partial push (an `action:` on an item) without an `edges:` key leaves the
// layer's edges alone: nothing is deleted and nothing is refused.
func TestPushGraphPartialWithoutEdgesKeyDeletesNothing(t *testing.T) {
	const layer = "99999999-9999-9999-9999-999999999999"
	const actor = "88888888-8888-8888-8888-888888888888"
	m := &pushMock{
		layerNodes: `[{"id":"` + actor + `","laId":7}]`,
		layerEdges: `[{"id":"e1","source":"` + actor + `","target":"` + actor + `","laId":9}]`,
	}
	srv := m.server(t)

	g, err := parseGraphFile([]byte("layerId: " + layer + "\nactors:\n  - id: " + actor + "\n    title: A\n    action: update\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res, err := newGraphSyncer(srv.URL, "t", "ws-push-partial").pushGraph(context.Background(), g, layer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	if res.EdgesDeleted != 0 || res.ActorsDeleted != 0 {
		t.Errorf("deleted %d edge(s), %d actor(s); want none", res.EdgesDeleted, res.ActorsDeleted)
	}
	for _, batch := range m.manage {
		for _, it := range batch {
			if it.Action == "delete" {
				t.Errorf("delete sent in a partial push: %+v", it)
			}
		}
	}
}

// A full-sync file with an explicit `edges: []` still removes the layer's edges.
func TestPushGraphExplicitEmptyEdgesDeletesLayerEdges(t *testing.T) {
	const layer = "aaaaaaaa-0000-0000-0000-000000000001"
	const actor = "88888888-8888-8888-8888-888888888888"
	m := &pushMock{
		layerNodes: `[{"id":"` + actor + `","laId":7}]`,
		layerEdges: `[{"id":"e1","source":"` + actor + `","target":"` + actor + `","laId":9}]`,
	}
	srv := m.server(t)

	g, err := parseGraphFile([]byte("layerId: " + layer + "\nactors:\n  - id: " + actor + "\n    title: A\nedges: []\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res, err := newGraphSyncer(srv.URL, "t", "ws-push-emptyedges").pushGraph(context.Background(), g, layer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	deleted := false
	for _, it := range m.edgeItems() {
		if it.Action == "delete" && it.Data.ID == "e1" && it.Data.LaID == 9 {
			deleted = true
		}
	}
	if res.EdgesDeleted != 1 || !deleted {
		t.Errorf("EdgesDeleted = %d, delete sent = %v; want 1, true", res.EdgesDeleted, deleted)
	}
}
