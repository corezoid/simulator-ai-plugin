package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
)

// Drawing an edge on a layer.
//
// A link (createLink / massLink) is only a relation between two actors. A layer
// shows it once the edge is PLACED on that layer, and the placement has to name
// the two node placements it connects (laIdSource / laIdTarget). The backend
// accepts an edge placement without them, but such an edge is not drawn when the
// layer is opened in the editor (verified in the editor: the layer counts the
// edge, no line appears). The helpers below resolve the la ids from the layer so
// no tool path stores such an invisible placement, and tell the caller whenever
// a link exists without being drawn.

// laIDString renders a layer placement id as the backend's manage schema wants
// it (a string). Placement ids arrive as JSON numbers or numeric strings
// depending on the endpoint; nil / "" / 0 mean "not set".
func laIDString(v any) string {
	var s string
	switch t := v.(type) {
	case string:
		s = strings.TrimSpace(t)
	case float64:
		s = strconv.FormatInt(int64(t), 10)
	case int:
		s = strconv.Itoa(t)
	}
	if s == "0" {
		return ""
	}
	return s
}

// edgeRow is one placement of an edge on a layer.
type edgeRow struct{ laID, laSrc, laTgt string }

// invisible reports a placement stored without node placements — the kind the
// editor does not draw.
func (r edgeRow) invisible() bool { return r.laSrc == "" && r.laTgt == "" }

// ---- layerView: what is placed on a layer, read with as few requests as possible ----

const (
	layerPageSize = 50 // the backend caps paginated layer reads at 50
	// bulkLookupMin is the number of per-actor lookups from which reading the
	// layer's nodes page by page is even considered (it costs a stats request to
	// find out whether it is cheaper).
	bulkLookupMin = 6
	// lookupWorkers bounds the per-element lookups prepare runs in parallel.
	lookupWorkers = 8
)

// layerView answers "where is this actor / edge placed on the layer". The
// authority is one exist request per element, cached. Two things keep a large
// call fast without weakening that:
//
//   - prepare may read the layer's nodes page by page and take the actors it
//     FINDS from that read. The paginated read has no stable order and skips
//     what the caller cannot see, so it is used only when it returned exactly as
//     many placements as the layer's counter reports — and even then only for
//     actors it found: "not on the layer" always comes from an exist request.
//   - edge placements are always read per edge (a missed row would mean a
//     second line drawn on top of the first), and prepare runs the remaining
//     per-element lookups in parallel.
type layerView struct {
	ctx     context.Context //nolint:containedctx // request-scoped helper, never outlives the call
	c       *apiclient.Client
	layerID string

	mu    sync.Mutex
	nodes map[string][]string  // actor id → laIds
	edges map[string][]edgeRow // edge id → placements
}

func newLayerView(ctx context.Context, c *apiclient.Client, layerID string) *layerView {
	return &layerView{ctx: ctx, c: c, layerID: layerID, nodes: map[string][]string{}, edges: map[string][]edgeRow{}}
}

// exist asks the layer for the placements of one element
// (POST /graph_layers/exist/{layerId}); an empty list means "not on the layer".
func (v *layerView) exist(id, kind string) ([]map[string]any, error) {
	resp, err := v.c.Do(v.ctx, "POST", "/graph_layers/exist/"+ecore.Seg(v.layerID), nil, map[string]any{"id": id, "type": kind})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return nil, fmt.Errorf("parse layer placements of %s %s: %w", kind, id, err)
	}
	return out.Data, nil
}

// nodeLaIDs returns the placement ids of an actor on the layer — one per
// placement, so an actor placed twice yields two.
func (v *layerView) nodeLaIDs(actorID string) ([]string, error) {
	v.mu.Lock()
	ids, ok := v.nodes[actorID]
	v.mu.Unlock()
	if ok {
		return ids, nil
	}
	rows, err := v.exist(actorID, "node")
	if err != nil {
		return nil, err
	}
	ids = make([]string, 0, len(rows))
	for _, r := range rows {
		if id := laIDString(r["laId"]); id != "" {
			ids = append(ids, id)
		}
	}
	v.mu.Lock()
	v.nodes[actorID] = ids
	v.mu.Unlock()
	return ids, nil
}

// edgeRows returns the placements of an edge on the layer.
func (v *layerView) edgeRows(edgeID string) ([]edgeRow, error) {
	v.mu.Lock()
	rows, ok := v.edges[edgeID]
	v.mu.Unlock()
	if ok {
		return rows, nil
	}
	raw, err := v.exist(edgeID, "edge")
	if err != nil {
		return nil, err
	}
	rows = make([]edgeRow, 0, len(raw))
	for _, r := range raw {
		rows = append(rows, edgeRow{laID: laIDString(r["laId"]), laSrc: laIDString(r["laIdSource"]), laTgt: laIDString(r["laIdTarget"])})
	}
	v.mu.Lock()
	v.edges[edgeID] = rows
	v.mu.Unlock()
	return rows, nil
}

// prepare is told which actors and edges the caller is about to look up and
// warms the cache for them. It never fails: whatever it could not load is
// looked up (and its error reported) when the caller asks for it.
func (v *layerView) prepare(actorIDs, edgeIDs []string) {
	actors := uncached(actorIDs, v.nodes)
	if len(actors) >= bulkLookupMin {
		v.readNodes(len(actors))
		actors = uncached(actors, v.nodes) // what the bulk read did not find
	}
	type job struct{ id, kind string }
	var jobs []job
	for _, id := range actors {
		jobs = append(jobs, job{id, "node"})
	}
	for _, id := range uncached(edgeIDs, v.edges) {
		jobs = append(jobs, job{id, "edge"})
	}
	if len(jobs) < 2 {
		return
	}
	queue := make(chan job)
	var wg sync.WaitGroup
	for w := 0; w < min(lookupWorkers, len(jobs)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range queue {
				if j.kind == "node" {
					_, _ = v.nodeLaIDs(j.id)
				} else {
					_, _ = v.edgeRows(j.id)
				}
			}
		}()
	}
	for _, j := range jobs {
		queue <- j
	}
	close(queue)
	wg.Wait()
}

// readNodes reads the layer's node placements page by page when that takes
// fewer requests than `need` per-actor lookups, and caches the actors it found.
func (v *layerView) readNodes(need int) {
	resp, err := v.c.Do(v.ctx, "GET", "/graph_layers/stats/"+ecore.Seg(v.layerID), nil, nil)
	if err != nil {
		return
	}
	var stats struct {
		Data struct {
			Nodes float64 `json:"nodes"`
		} `json:"data"`
	}
	if json.Unmarshal(resp, &stats) != nil {
		return
	}
	total := int(stats.Data.Nodes)
	if need <= pagesFor(total) {
		return
	}
	rows, ok := v.readAll("nodes", "id,laId", total)
	if !ok {
		return
	}
	found := map[string][]string{}
	for _, r := range rows {
		id, _ := r["id"].(string)
		if la := laIDString(r["laId"]); id != "" && la != "" {
			found[id] = append(found[id], la)
		}
	}
	v.mu.Lock()
	for id, las := range found {
		if _, cached := v.nodes[id]; !cached {
			v.nodes[id] = las
		}
	}
	v.mu.Unlock()
}

// pagesFor is the number of requests a full paginated read of total rows takes
// (the read stops at the first empty page, hence the +1).
func pagesFor(total int) int { return total/layerPageSize + 2 }

// uncached returns the distinct, non-empty ids that are not in the cache yet.
func uncached[T any](ids []string, cache map[string]T) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if _, ok := cache[id]; !ok && id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// readAll pages through one collection of the layer. ok is false — and the rows
// must not be used — unless it saw exactly `total` distinct placements: the
// paginated read has no stable order and skips elements the caller cannot see,
// so a read that disagrees with the layer's counter proves nothing.
func (v *layerView) readAll(kind, filter string, total int) ([]map[string]any, bool) {
	var all []map[string]any
	seen := map[string]bool{}
	for page := 0; page < pagesFor(total)+1; page++ {
		q := url.Values{}
		q.Set("type", kind)
		q.Set("limit", strconv.Itoa(layerPageSize))
		q.Set("offset", strconv.Itoa(page*layerPageSize))
		q.Set("filter", filter)
		resp, err := v.c.Do(v.ctx, "GET", "/graph_layers/paginated/"+ecore.Seg(v.layerID), q, nil)
		if err != nil {
			return nil, false
		}
		var out struct {
			Data []map[string]any `json:"data"`
		}
		if json.Unmarshal(resp, &out) != nil {
			return nil, false
		}
		if len(out.Data) == 0 {
			return all, len(seen) == total
		}
		for _, r := range out.Data {
			la := laIDString(r["laId"])
			if la == "" || seen[la] {
				continue
			}
			seen[la] = true
			all = append(all, r)
		}
	}
	return nil, false // more pages than the counter allows for: do not trust it
}

// endpointLaID resolves the single placement of an edge endpoint on the layer.
// role is "source" or "target". It fails — saying what to do next — when the
// actor is not on the layer or is placed more than once.
func (v *layerView) endpointLaID(actorID, role string) (string, error) {
	ids, err := v.nodeLaIDs(actorID)
	if err != nil {
		return "", fmt.Errorf("could not read the layer placement of %s actor %s: %w", role, actorID, err)
	}
	param := "laIdSource"
	if role == "target" {
		param = "laIdTarget"
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("%s actor %s is not on layer %s — place it first with manageLayerActors "+
			"(items:[{action:\"create\",data:{id:%q,type:\"node\",position:{x,y}}}]), then place the edge",
			role, actorID, v.layerID, actorID)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("%s actor %s is placed %d times on layer %s (laId %s) — pass %s explicitly "+
			"to manageLayerActors to choose which placement the line connects to",
			role, actorID, len(ids), v.layerID, strings.Join(ids, ", "), param)
	}
}

// edgeCreateItem is the manage-layer item that draws an edge.
func edgeCreateItem(edgeID, laSrc, laTgt string) map[string]any {
	return map[string]any{"action": "create", "data": map[string]any{
		"id": edgeID, "type": "edge", "laIdSource": laSrc, "laIdTarget": laTgt,
	}}
}

// invisibleRowDeletes returns manage-layer items that remove the edge's
// placements stored without node placements. They are sent together with the
// drawn placement that replaces them, so the layer does not keep a second,
// undrawn row for the same edge. done dedups across the items of one request.
func invisibleRowDeletes(edgeID string, rows []edgeRow, done map[string]bool) []any {
	var out []any
	for _, r := range rows {
		if !r.invisible() || done[r.laID] {
			continue
		}
		la, err := strconv.Atoi(r.laID)
		if err != nil {
			continue
		}
		done[r.laID] = true
		out = append(out, map[string]any{"action": "delete", "data": map[string]any{"id": edgeID, "type": "edge", "laId": la}})
	}
	return out
}

// ---- createLink / massLink: the placement report ----

// linkPlacement tells, for one link, whether it is drawn on a layer.
type linkPlacement struct {
	EdgeID     string `json:"edgeId,omitempty"`
	Source     string `json:"source,omitempty"`
	Target     string `json:"target,omitempty"`
	Placed     bool   `json:"placed"`
	Reason     string `json:"reason"`
	LaIDSource string `json:"laIdSource,omitempty"`
	LaIDTarget string `json:"laIdTarget,omitempty"`
}

// createdLink is one link of a create response. Err is set for a link the
// backend refused (massLink answers 200 with per-item errors).
type createdLink struct {
	ID, Source, Target, Err string
}

const (
	reasonPlaced        = "placed on the layer with laIdSource and laIdTarget"
	reasonAlreadyDrawn  = "already drawn on this layer between the same two placements — not placed again"
	reasonSameCall      = "same edge as an earlier item of this call — placed once"
	reasonNoLinkInReply = "the response carries no link id/source/target — check the link with existLink, then place it with manageLayerActors (laIdSource + laIdTarget)"
	// reasonNotRequested is reported when no layerId was given: the caller must
	// not be left believing that a created link is visible anywhere.
	reasonNotRequested = "link created but NOT drawn on any layer — pass layerId (where this tool offers it), " +
		"or place it with manageLayerActors (type:\"edge\", laIdSource, laIdTarget)"
)

// reasonNotDrawnActorMode is reasonNotRequested for an actor session, which has
// neither layerId nor manageLayerActors: it states the fact and names no tool.
const reasonNotDrawnActorMode = "link created; a link is a relation only and is NOT drawn on any layer by this call"

// notDrawnReason picks the "not drawn" wording for the session the call came from.
func notDrawnReason(args map[string]any) string {
	if actorMode, _ := args[actorModeArg].(bool); actorMode {
		return reasonNotDrawnActorMode
	}
	return reasonNotRequested
}

// linkLayerID returns the validated layerId argument of createLink / massLink,
// or "" when the caller did not ask for placement.
func linkLayerID(args map[string]any) (string, error) {
	raw, present := args["layerId"]
	if !present || raw == nil {
		return "", nil
	}
	id, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("layerId must be a layer actor UUID string, got %T", raw)
	}
	if id == "" { // clients like MCP Inspector send "" for an unset field
		return "", nil
	}
	if !ecore.IsUUID(id) {
		return "", fmt.Errorf("layerId must be a layer actor UUID, got %q", id)
	}
	return id, nil
}

// resolveCreateLink validates the optional layerId before anything is created,
// then applies the hierarchy edge-type default.
func resolveCreateLink(ctx context.Context, args map[string]any, c *apiclient.Client) error {
	if _, err := linkLayerID(args); err != nil {
		return err
	}
	return resolveHierarchyEdgeType(ctx, args, c)
}

// resolveMassLink is resolveCreateLink for the array form.
func resolveMassLink(ctx context.Context, args map[string]any, c *apiclient.Client) error {
	if _, err := linkLayerID(args); err != nil {
		return err
	}
	return resolveHierarchyForLinks(ctx, args, c)
}

// reportLinks builds the per-link placement report. Without a layerId nothing is
// placed and every created link is reported as not drawn, with notDrawn as the
// reason.
func reportLinks(ctx context.Context, c *apiclient.Client, layerID, notDrawn string, links []createdLink) []linkPlacement {
	if layerID != "" {
		return placeLinksOnLayer(ctx, c, layerID, links)
	}
	out := make([]linkPlacement, len(links))
	for i, l := range links {
		out[i] = linkPlacement{EdgeID: l.ID, Source: l.Source, Target: l.Target, Reason: notDrawn}
		if l.Err != "" {
			out[i].Reason = "link not created: " + l.Err
		}
	}
	return out
}

// placeLinksOnLayer draws each created link on the layer and reports the outcome
// per link, in input order. It never fails: the links already exist, so one that
// could not be drawn is reported as placed:false with the reason. The endpoints
// come from the RESPONSE, not the request — the backend may answer with an
// existing link stored in the opposite direction.
func placeLinksOnLayer(ctx context.Context, c *apiclient.Client, layerID string, links []createdLink) []linkPlacement {
	out := make([]linkPlacement, len(links))
	view := newLayerView(ctx, c, layerID)
	var actorIDs, edgeIDs []string
	for _, l := range links {
		if l.Err == "" && l.ID != "" && l.Source != "" && l.Target != "" {
			actorIDs = append(actorIDs, l.Source, l.Target)
			edgeIDs = append(edgeIDs, l.ID)
		}
	}
	view.prepare(actorIDs, edgeIDs)

	queued := map[string]bool{}  // edgeId|laSrc|laTgt already in the request
	deleted := map[string]bool{} // laIds of invisible rows already queued for removal
	// Deletes go BEFORE creates in the request: the backend validates an edge's
	// laIds from the last item that names the edge, so a delete after the create
	// would hide the create's laIds from that check. It applies deletes while
	// walking the items and inserts afterwards, so this order is also safe.
	var creates, deletes []any
	var pending, riders []int // out indexes waiting on the manage request

	for i, l := range links {
		out[i] = linkPlacement{EdgeID: l.ID, Source: l.Source, Target: l.Target}
		p := &out[i]
		if l.Err != "" {
			p.Reason = "link not created: " + l.Err
			continue
		}
		if l.ID == "" || l.Source == "" || l.Target == "" {
			p.Reason = reasonNoLinkInReply
			continue
		}
		laSrc, err := view.endpointLaID(l.Source, "source")
		if err != nil {
			p.Reason = err.Error()
			continue
		}
		laTgt, err := view.endpointLaID(l.Target, "target")
		if err != nil {
			p.Reason = err.Error()
			continue
		}
		p.LaIDSource, p.LaIDTarget = laSrc, laTgt
		key := l.ID + "|" + laSrc + "|" + laTgt
		if queued[key] {
			riders = append(riders, i)
			continue
		}
		rows, err := view.edgeRows(l.ID)
		if err != nil {
			p.Reason = fmt.Sprintf("could not check whether the edge is already on layer %s: %v", layerID, err)
			continue
		}
		drawn := false
		for _, r := range rows {
			if r.laSrc == laSrc && r.laTgt == laTgt {
				drawn = true
				break
			}
		}
		if drawn {
			p.Placed, p.Reason = true, reasonAlreadyDrawn
			continue
		}
		queued[key] = true
		creates = append(creates, edgeCreateItem(l.ID, laSrc, laTgt))
		deletes = append(deletes, invisibleRowDeletes(l.ID, rows, deleted)...)
		pending = append(pending, i)
	}

	if len(creates) == 0 {
		return out
	}
	items := append(deletes, creates...)
	_, err := c.Do(ctx, "POST", "/graph_layers/actors/"+ecore.Seg(layerID), nil, items)
	for _, i := range pending {
		if err != nil {
			out[i].Reason = fmt.Sprintf("the link exists but the layer refused the placement: %v — "+
				"retry with manageLayerActors (laIdSource %s, laIdTarget %s)", err, out[i].LaIDSource, out[i].LaIDTarget)
			continue
		}
		out[i].Placed, out[i].Reason = true, reasonPlaced
	}
	for _, i := range riders {
		if err != nil {
			out[i].Reason = "the link exists but the layer refused the placement of this edge (see the earlier item of this call)"
			continue
		}
		out[i].Placed, out[i].Reason = true, reasonSameCall
	}
	return out
}

// withFields returns resp with extra top-level fields added; the fields resp
// already has (`data`, …) are carried over as they are. A response that is not a
// JSON object is kept verbatim under "response".
func withFields(resp []byte, extra map[string]any) []byte {
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(resp, &obj); err != nil {
		obj = map[string]json.RawMessage{}
		if raw, mErr := json.Marshal(string(resp)); mErr == nil {
			obj["response"] = raw
		}
	}
	for k, v := range extra {
		if raw, err := json.Marshal(v); err == nil {
			obj[k] = raw
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return resp
	}
	return out
}

// finishCreateLink adds `placement` to the createLink answer: the edge drawn on
// args.layerId, or — without layerId — the plain statement that it is not drawn.
func finishCreateLink(ctx context.Context, args map[string]any, c *apiclient.Client, resp []byte) []byte {
	layerID, _ := linkLayerID(args) // validated by Resolve
	var parsed struct {
		Data struct {
			ID     string `json:"id"`
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"data"`
	}
	_ = json.Unmarshal(resp, &parsed)
	link := createdLink{ID: parsed.Data.ID, Source: parsed.Data.Source, Target: parsed.Data.Target}
	extra := map[string]any{"placement": reportLinks(ctx, c, layerID, notDrawnReason(args), []createdLink{link})[0]}
	if layerID != "" {
		extra["layerId"] = layerID
	}
	return withFields(resp, extra)
}

// finishMassLink is finishCreateLink for the array form: one placement entry per
// link of the response, plus counts so an undrawn edge cannot be overlooked.
func finishMassLink(ctx context.Context, args map[string]any, c *apiclient.Client, resp []byte) []byte {
	layerID, _ := linkLayerID(args) // validated by Resolve
	var parsed struct {
		Data []struct {
			Error  bool   `json:"error"`
			ErrMsg string `json:"errMsg"`
			Data   struct {
				ID     string `json:"id"`
				Source string `json:"source"`
				Target string `json:"target"`
			} `json:"data"`
		} `json:"data"`
	}
	_ = json.Unmarshal(resp, &parsed)
	links := make([]createdLink, 0, len(parsed.Data))
	for _, it := range parsed.Data {
		l := createdLink{ID: it.Data.ID, Source: it.Data.Source, Target: it.Data.Target}
		if it.Error {
			l.Err = it.ErrMsg
			if l.Err == "" {
				l.Err = "the backend reported an error for this link"
			}
		}
		links = append(links, l)
	}
	placements := reportLinks(ctx, c, layerID, notDrawnReason(args), links)
	placed := 0
	for _, p := range placements {
		if p.Placed {
			placed++
		}
	}
	extra := map[string]any{
		"placements":     placements,
		"placedCount":    placed,
		"notPlacedCount": len(placements) - placed,
	}
	if layerID != "" {
		extra["layerId"] = layerID
	}
	return withFields(resp, extra)
}

// ---- manageLayerActors: an edge is never forwarded without both la ids ----

// manageNodesFirstKey is the args slot where resolveManageLayer leaves the
// response of the nodes-first request for finishManageLayer / failManageLayer.
// It is not a declared Param, so it never reaches the API or the schema.
const manageNodesFirstKey = "\x00manageLayerActors.nodesFirst"

// resolveManageLayer makes sure every edge "create" item carries laIdSource and
// laIdTarget before it is sent:
//
//   - a la id the caller gave is kept;
//   - a missing one is resolved from the layer when that endpoint actor is placed
//     exactly once, and the call is rejected (nothing sent) when it is not on the
//     layer or placed several times;
//   - when the endpoint is a node placed by this same call, its la id does not
//     exist yet — the call is split: everything except the edge placements goes
//     first, the la ids are read from that response's nodesMap, and the edges
//     follow as the operation's own request. finishManageLayer merges the two
//     answers.
//
// For an edge whose la ids it filled in, it also removes that edge's existing
// placement without la ids (not drawn) in the request that adds the drawn one.
// Reading a link costs one request per such edge — there is no bulk route for it.
func resolveManageLayer(ctx context.Context, args map[string]any, c *apiclient.Client) error {
	items, ok := args["items"].([]any)
	if !ok {
		return nil // the required-parameter / backend schema check reports it
	}
	layerID, _ := args["actorId"].(string)
	if layerID == "" {
		return nil
	}

	type edgeItem struct {
		index    int
		data     map[string]any
		id       string
		src, tgt string // endpoint actors, read only when a la id is missing
		resolved bool   // the tool had to fill in a la id for this edge
	}
	placingNow := map[string]int{}   // actor id → node creates in this call
	explicitDel := map[string]bool{} // edge ids / laIds this call already deletes
	var edges []edgeItem
	for i, raw := range items {
		if data := manageItemData(raw, "create", "node"); data != nil {
			if id, _ := data["id"].(string); id != "" {
				placingNow[id]++
			}
		}
		if data := manageItemData(raw, "delete", "edge"); data != nil {
			if la := laIDString(data["laId"]); la != "" {
				explicitDel["la:"+la] = true
			} else if id, _ := data["id"].(string); id != "" {
				explicitDel["id:"+id] = true
			}
		}
		if data := manageItemData(raw, "create", "edge"); data != nil {
			if id, _ := data["id"].(string); id != "" {
				edges = append(edges, edgeItem{index: i, data: data, id: id})
			}
		}
	}
	if len(edges) == 0 {
		return nil
	}

	// Endpoints of the edges that miss a la id. An edge that came with both is
	// forwarded as it is, with no request spent on it: its link is not read and
	// its existing placements are not inspected.
	var lookupActors, edgeIDs []string
	for i := range edges {
		e := &edges[i]
		if laIDString(e.data["laIdSource"]) != "" && laIDString(e.data["laIdTarget"]) != "" {
			continue
		}
		e.resolved = true
		edgeIDs = append(edgeIDs, e.id)
		src, tgt, err := edgeEndpoints(ctx, c, e.id)
		if err != nil {
			return fmt.Errorf("items[%d]: edge %s is only drawn when placed with laIdSource and laIdTarget, "+
				"and they could not be resolved: %w", e.index, e.id, err)
		}
		e.src, e.tgt = src, tgt
		lookupActors = append(lookupActors, src, tgt)
	}
	view := newLayerView(ctx, c, layerID)
	view.prepare(lookupActors, edgeIDs)

	// Resolve what the layer already knows; collect what waits for nodesMap.
	type waiting struct {
		e       *edgeItem
		key     string
		actorID string
		role    string
	}
	var wait []waiting
	for i := range edges {
		e := &edges[i]
		for _, ep := range []struct{ role, actorID, key string }{
			{"source", e.src, "laIdSource"},
			{"target", e.tgt, "laIdTarget"},
		} {
			if laIDString(e.data[ep.key]) != "" {
				continue
			}
			switch n := placingNow[ep.actorID]; {
			case n == 1:
				// Placed by this call AND already on the layer: two placements to
				// choose from, exactly like an actor placed twice — the tool does
				// not pick one silently.
				had, err := view.nodeLaIDs(ep.actorID)
				if err != nil {
					return fmt.Errorf("items[%d]: edge %s: could not read the layer placement of %s actor %s: %w",
						e.index, e.id, ep.role, ep.actorID, err)
				}
				if len(had) > 0 {
					return fmt.Errorf("items[%d]: edge %s: its %s actor %s is already on layer %s (laId %s) and is placed again by this call — "+
						"place the node first, then place the edge with %s set to the laId it should connect to "+
						"(an existing one, or the new one from data.nodesMap)",
						e.index, e.id, ep.role, ep.actorID, layerID, strings.Join(had, ", "), ep.key)
				}
				wait = append(wait, waiting{e: e, key: ep.key, actorID: ep.actorID, role: ep.role})
				continue
			case n > 1:
				return fmt.Errorf("items[%d]: edge %s: its %s actor %s is placed %d times by this call — "+
					"place the nodes first, then place the edge with %s set to the laId (from data.nodesMap) it should connect to",
					e.index, e.id, ep.role, ep.actorID, n, ep.key)
			}
			id, err := view.endpointLaID(ep.actorID, ep.role)
			if err != nil {
				return fmt.Errorf("items[%d]: edge %s is only drawn when placed with %s: %w", e.index, e.id, ep.key, err)
			}
			e.data[ep.key] = id
		}
	}

	// Replace placements that were stored without la ids.
	var cleanup []any
	done := map[string]bool{}
	for i := range edges {
		e := &edges[i]
		if !e.resolved || explicitDel["id:"+e.id] {
			continue
		}
		rows, err := view.edgeRows(e.id)
		if err != nil {
			continue // best effort: the drawn placement matters, the stale row is cosmetic
		}
		for _, r := range rows {
			if explicitDel["la:"+r.laID] {
				done[r.laID] = true
			}
		}
		cleanup = append(cleanup, invisibleRowDeletes(e.id, rows, done)...)
	}

	if len(wait) == 0 {
		if len(cleanup) > 0 {
			// Deletes first — see placeLinksOnLayer for why the order matters.
			args["items"] = append(cleanup, items...)
		}
		return nil
	}

	// Nodes first: everything that is not an edge placement.
	var first, second []any
	for _, raw := range items {
		if manageItemData(raw, "create", "edge") != nil {
			second = append(second, raw)
		} else {
			first = append(first, raw)
		}
	}
	query := url.Values{}
	if withNum, _ := args["withNum"].(bool); withNum {
		query.Set("withNum", "true")
	}
	resp, err := c.Do(ctx, "POST", "/graph_layers/actors/"+ecore.Seg(layerID), query, first)
	if err != nil {
		return fmt.Errorf("placing the nodes (first of two requests; nothing was changed): %w", err)
	}
	var placed struct {
		Data struct {
			NodesMap []struct {
				LaID    any    `json:"laId"`
				ActorID string `json:"actorId"`
			} `json:"nodesMap"`
		} `json:"data"`
	}
	_ = json.Unmarshal(resp, &placed)
	newLaID := map[string]string{}
	for _, n := range placed.Data.NodesMap {
		if la := laIDString(n.LaID); la != "" {
			newLaID[n.ActorID] = la
		}
	}
	for _, w := range wait {
		la := newLaID[w.actorID]
		if la == "" {
			return fmt.Errorf("items[%d]: the nodes and deletes of this call were applied, but edge %s was NOT placed: "+
				"the response carried no laId for its %s node %s. Read the node's laId (getLayerActorsPaginated type=nodes) "+
				"and place the edge with laIdSource and laIdTarget",
				w.e.index, w.e.id, w.role, w.actorID)
		}
		w.e.data[w.key] = la
	}
	args["items"] = append(cleanup, second...)
	args[manageNodesFirstKey] = resp
	return nil
}

// finishManageLayer merges the nodes-first response into the edges response
// when resolveManageLayer split the call: one `data.nodesMap` + `data.edgesMap`,
// as a single request would have returned. An unsplit call is returned as is.
func finishManageLayer(_ context.Context, args map[string]any, _ *apiclient.Client, resp []byte) []byte {
	first, ok := args[manageNodesFirstKey].([]byte)
	if !ok {
		return resp
	}
	type manageResp struct {
		Data struct {
			NodesMap []json.RawMessage `json:"nodesMap"`
			EdgesMap []json.RawMessage `json:"edgesMap"`
		} `json:"data"`
	}
	var a, b manageResp
	if json.Unmarshal(first, &a) != nil || json.Unmarshal(resp, &b) != nil {
		return withFields(resp, map[string]any{"nodesRequest": json.RawMessage(first)})
	}
	merged := map[string]any{
		"nodesMap": append(append([]json.RawMessage{}, a.Data.NodesMap...), b.Data.NodesMap...),
		"edgesMap": append(append([]json.RawMessage{}, a.Data.EdgesMap...), b.Data.EdgesMap...),
	}
	return withFields(resp, map[string]any{"data": merged})
}

// failManageLayer says what already happened when the edges request of a split
// call fails — the plain error would read as if nothing had been applied.
func failManageLayer(args map[string]any, err error) error {
	first, ok := args[manageNodesFirstKey].([]byte)
	if !ok {
		return err
	}
	return fmt.Errorf("the nodes and deletes of this call WERE applied (response: %s), but placing the edges failed: %w — "+
		"do not place the nodes again; retry only the edge items", first, err)
}

// manageItemData returns the data object of a manage-layer item with the given
// action and type, or nil for anything else.
func manageItemData(raw any, action, kind string) map[string]any {
	item, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	if a, _ := item["action"].(string); a != action {
		return nil
	}
	data, ok := item["data"].(map[string]any)
	if !ok {
		return nil
	}
	if t, _ := data["type"].(string); t != kind {
		return nil
	}
	return data
}

// edgeEndpoints reads a link's source and target actor ids.
func edgeEndpoints(ctx context.Context, c *apiclient.Client, edgeID string) (src, tgt string, err error) {
	resp, err := c.Do(ctx, "GET", "/actors/link/"+ecore.Seg(edgeID), nil, nil)
	if err != nil {
		return "", "", fmt.Errorf("read link %s: %w", edgeID, err)
	}
	var out struct {
		Data struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return "", "", fmt.Errorf("parse link %s: %w", edgeID, err)
	}
	if out.Data.Source == "" || out.Data.Target == "" {
		return "", "", errors.New("link " + edgeID + " has no source/target in the response — pass laIdSource and laIdTarget explicitly")
	}
	return out.Data.Source, out.Data.Target, nil
}
