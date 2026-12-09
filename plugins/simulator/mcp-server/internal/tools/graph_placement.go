package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
)

// Drawing an edge on a layer.
//
// A link (createLink / massLink) is only a row in actors_edges; the canvas draws
// layer_to_edges rows, and only those that carry BOTH endpoint placements
// (laIdSource / laIdTarget): the editor selects edges by
// `la_id_source IN (...) OR la_id_target IN (...)`, so a placement stored with
// NULL la ids answers 200 and is never rendered. The helpers below resolve the
// la ids from the layer so no tool path can store such an invisible placement.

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

// layerElementPlacements asks the layer for the placements of one element
// (POST /graph_layers/exist/{layerId}); an empty list means "not on the layer".
func layerElementPlacements(ctx context.Context, c *apiclient.Client, layerID, id, kind string) ([]map[string]any, error) {
	resp, err := c.Do(ctx, "POST", "/graph_layers/exist/"+ecore.Seg(layerID), nil, map[string]any{"id": id, "type": kind})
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

// layerNodeLaIDs returns the placement ids (laId) of an actor on a layer — one
// per placement, so an actor placed twice yields two.
func layerNodeLaIDs(ctx context.Context, c *apiclient.Client, layerID, actorID string) ([]string, error) {
	rows, err := layerElementPlacements(ctx, c, layerID, actorID, "node")
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		if id := laIDString(r["laId"]); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// edgeDrawnOnLayer reports whether the edge already has a placement on the layer
// between exactly these two node placements. Edge placements are plain INSERTs,
// so placing the same pair again draws a second line on top of the first.
func edgeDrawnOnLayer(ctx context.Context, c *apiclient.Client, layerID, edgeID, laSrc, laTgt string) (bool, error) {
	rows, err := layerElementPlacements(ctx, c, layerID, edgeID, "edge")
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if laIDString(r["laIdSource"]) == laSrc && laIDString(r["laIdTarget"]) == laTgt {
			return true, nil
		}
	}
	return false, nil
}

// endpointLaID resolves the single placement of an edge endpoint on a layer.
// role is "source" or "target". It fails — saying what to do next — when the
// actor is not on the layer or is placed more than once.
func endpointLaID(ctx context.Context, c *apiclient.Client, layerID, actorID, role string, cache map[string][]string) (string, error) {
	ids, ok := cache[actorID]
	if !ok {
		var err error
		if ids, err = layerNodeLaIDs(ctx, c, layerID, actorID); err != nil {
			return "", fmt.Errorf("could not read the layer placement of %s actor %s: %w", role, actorID, err)
		}
		cache[actorID] = ids
	}
	param := "laIdSource"
	if role == "target" {
		param = "laIdTarget"
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("%s actor %s is not on layer %s — place it first with manageLayerActors "+
			"(items:[{action:\"create\",data:{id:%q,type:\"node\",position:{x,y}}}]), then place the edge",
			role, actorID, layerID, actorID)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("%s actor %s is placed %d times on layer %s (laId %s) — pass %s explicitly "+
			"to manageLayerActors to choose which placement the line connects to",
			role, actorID, len(ids), layerID, strings.Join(ids, ", "), param)
	}
}

// ---- createLink / massLink: optional layerId ----

// linkPlacement is the per-link outcome reported when layerId is given.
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
)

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

// placeLinksOnLayer draws each created link on the layer and reports the outcome
// per link, in input order. It never fails: the links already exist, so one that
// could not be drawn is reported as placed:false with the reason. The endpoints
// come from the RESPONSE, not the request — the backend may answer with an
// existing link stored in the opposite direction.
func placeLinksOnLayer(ctx context.Context, c *apiclient.Client, layerID string, links []createdLink) []linkPlacement {
	out := make([]linkPlacement, len(links))
	nodeCache := map[string][]string{}
	queued := map[string]bool{} // edgeId|laSrc|laTgt already in the request
	var items []any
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
		laSrc, err := endpointLaID(ctx, c, layerID, l.Source, "source", nodeCache)
		if err != nil {
			p.Reason = err.Error()
			continue
		}
		laTgt, err := endpointLaID(ctx, c, layerID, l.Target, "target", nodeCache)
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
		drawn, err := edgeDrawnOnLayer(ctx, c, layerID, l.ID, laSrc, laTgt)
		if err != nil {
			p.Reason = fmt.Sprintf("could not check whether the edge is already on layer %s: %v", layerID, err)
			continue
		}
		if drawn {
			p.Placed, p.Reason = true, reasonAlreadyDrawn
			continue
		}
		queued[key] = true
		items = append(items, map[string]any{"action": "create", "data": map[string]any{
			"id": l.ID, "type": "edge", "laIdSource": laSrc, "laIdTarget": laTgt,
		}})
		pending = append(pending, i)
	}

	if len(items) == 0 {
		return out
	}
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

// withPlacement returns resp with extra top-level fields added. A response that
// is not a JSON object is kept verbatim under "response".
func withPlacement(resp []byte, extra map[string]any) []byte {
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

// finishCreateLink draws the created link on args.layerId. Without layerId the
// response is returned untouched.
func finishCreateLink(ctx context.Context, args map[string]any, c *apiclient.Client, resp []byte) []byte {
	layerID, err := linkLayerID(args)
	if err != nil || layerID == "" {
		return resp
	}
	var parsed struct {
		Data struct {
			ID     string `json:"id"`
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"data"`
	}
	_ = json.Unmarshal(resp, &parsed)
	link := createdLink{ID: parsed.Data.ID, Source: parsed.Data.Source, Target: parsed.Data.Target}
	p := placeLinksOnLayer(ctx, c, layerID, []createdLink{link})[0]
	return withPlacement(resp, map[string]any{"layerId": layerID, "placement": p})
}

// finishMassLink is finishCreateLink for the array form: one placement entry per
// link of the response, plus counts so an undrawn edge cannot be overlooked.
func finishMassLink(ctx context.Context, args map[string]any, c *apiclient.Client, resp []byte) []byte {
	layerID, err := linkLayerID(args)
	if err != nil || layerID == "" {
		return resp
	}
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
	placements := placeLinksOnLayer(ctx, c, layerID, links)
	placed := 0
	for _, p := range placements {
		if p.Placed {
			placed++
		}
	}
	return withPlacement(resp, map[string]any{
		"layerId":        layerID,
		"placements":     placements,
		"placedCount":    placed,
		"notPlacedCount": len(placements) - placed,
	})
}

// ---- manageLayerActors: an edge is never forwarded without both la ids ----

// resolveEdgePlacementLaIDs fills laIdSource / laIdTarget on every edge "create"
// item that lacks one, from the layer's current node placements. It refuses the
// whole call (nothing is sent) when a la id cannot be determined: the backend
// would accept the item and store an edge nobody can see.
func resolveEdgePlacementLaIDs(ctx context.Context, args map[string]any, c *apiclient.Client) error {
	items, ok := args["items"].([]any)
	if !ok {
		return nil // the required-parameter / backend schema check reports it
	}
	layerID, _ := args["actorId"].(string)

	// Nodes placed by this same call have no laId yet.
	placingNow := map[string]bool{}
	for _, raw := range items {
		if data := manageItemData(raw, "node"); data != nil {
			if id, _ := data["id"].(string); id != "" {
				placingNow[id] = true
			}
		}
	}

	nodeCache := map[string][]string{}
	for i, raw := range items {
		data := manageItemData(raw, "edge")
		if data == nil {
			continue
		}
		laSrc, laTgt := laIDString(data["laIdSource"]), laIDString(data["laIdTarget"])
		if laSrc != "" && laTgt != "" {
			continue
		}
		edgeID, _ := data["id"].(string)
		if edgeID == "" || layerID == "" {
			continue // the backend schema check reports the missing id
		}
		src, tgt, err := edgeEndpoints(ctx, c, edgeID)
		if err != nil {
			return fmt.Errorf("items[%d]: edge %s is only drawn when placed with laIdSource and laIdTarget, "+
				"and they could not be resolved: %w", i, edgeID, err)
		}
		for _, ep := range []struct{ role, actorID, key, have string }{
			{"source", src, "laIdSource", laSrc},
			{"target", tgt, "laIdTarget", laTgt},
		} {
			if ep.have != "" {
				continue
			}
			if placingNow[ep.actorID] {
				return fmt.Errorf("items[%d]: edge %s cannot be placed in the same call as its %s node %s — "+
					"a node has no laId until it is placed. Place nodes first, read each laId from the response "+
					"data.nodesMap, then place edges in a second call with laIdSource and laIdTarget",
					i, edgeID, ep.role, ep.actorID)
			}
			id, err := endpointLaID(ctx, c, layerID, ep.actorID, ep.role, nodeCache)
			if err != nil {
				return fmt.Errorf("items[%d]: edge %s is only drawn when placed with %s: %w", i, edgeID, ep.key, err)
			}
			data[ep.key] = id
		}
	}
	return nil
}

// manageItemData returns the data object of a manage-layer "create" item of the
// given type, or nil for anything else.
func manageItemData(raw any, kind string) map[string]any {
	item, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	if action, _ := item["action"].(string); action != "create" {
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
