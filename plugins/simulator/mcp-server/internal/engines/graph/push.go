package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
)

// PushGraphResult holds the outcome of PushGraphFile.
type PushGraphResult struct {
	LayerID                                                                       string
	UpdatedGraph                                                                  GraphFile
	ActorsCreated, ActorsUpdated, ActorsUnchanged, ActorsDeleted, ActorsRecreated int
	EdgesCreated, EdgesDeleted                                                    int
	// EdgesNotPlaced counts links that were created but could not be drawn on
	// the layer (an endpoint has no placement); each is also named in Warnings.
	EdgesNotPlaced int
	Changes        map[string]string
	// Warnings collects non-fatal problems (e.g. a position update the server
	// rejected) so the caller can report them instead of silently claiming success.
	Warnings []string
}

// PushGraphFile syncs a parsed graph to the simulator API without touching the
// filesystem or environment variables.
//
//   - graph:         parsed graph to sync; graph.LayerID is used if layerID is empty
//   - workspaceID:   account/workspace ID used as accId in API URLs
//   - layerID:       target layer to sync (overrides graph.LayerID when graph.LayerID is empty)
//   - authorization: full Authorization header value, e.g. "Simulator <token>"
//   - baseURL:       simulator API base URL, e.g. "https://api.simulator.company/v/1.0"
func PushGraphFile(graph GraphFile, workspaceID, layerID, authorization, baseURL string) (PushGraphResult, error) {
	s := newGraphSyncer(baseURL, authorization, workspaceID)
	return s.pushGraph(context.Background(), graph, layerID)
}

// ---- Per-workspace cache ----

// workspaceCache holds API data that is stable within a workspace and can be
// reused across multiple PushGraphFile calls for the same workspaceID.
type workspaceCache struct {
	mu sync.RWMutex

	sysFormsLoaded bool
	sysForms       []SysFormItem
	formNameToID   map[string]int
	formIDToName   map[int]string

	edgeTypeID int // "hierarchy" edge type, 0 = not yet fetched

	formFields   map[int]map[string]interface{} // formId → field map
	actorFormIDs map[string]int                 // actor UUID → formId
}

func newWorkspaceCache() *workspaceCache {
	return &workspaceCache{
		formNameToID: map[string]int{},
		formIDToName: map[int]string{},
		formFields:   map[int]map[string]interface{}{},
		actorFormIDs: map[string]int{},
	}
}

var (
	wsCachesMu sync.RWMutex
	wsCaches   = map[string]*workspaceCache{}
)

func getWorkspaceCache(workspaceID string) *workspaceCache {
	wsCachesMu.RLock()
	c := wsCaches[workspaceID]
	wsCachesMu.RUnlock()
	if c != nil {
		return c
	}
	wsCachesMu.Lock()
	defer wsCachesMu.Unlock()
	if c = wsCaches[workspaceID]; c != nil { // double-check under write lock
		return c
	}
	c = newWorkspaceCache()
	wsCaches[workspaceID] = c
	return c
}

// ---- GraphSyncer ----

// GraphSyncer carries the HTTP config for one push operation.
// Expensive API data (forms, edge types) is cached in workspaceCache and
// reused across calls for the same workspaceID.
type GraphSyncer struct {
	baseURL     string
	auth        string // full Authorization header value, e.g. "Simulator <token>"
	workspaceID string
	httpClient  *http.Client
	cache       *workspaceCache
}

func newGraphSyncer(baseURL, authorization, workspaceID string) *GraphSyncer {
	return &GraphSyncer{
		baseURL:     strings.TrimSuffix(baseURL, "/"),
		auth:        authorization,
		workspaceID: workspaceID,
		httpClient:  ecore.APIHTTPClient(),
		cache:       getWorkspaceCache(workspaceID),
	}
}

// ---- HTTP primitives ----

func (s *GraphSyncer) get(ctx context.Context, apiURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", s.auth)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, ecore.HTTPStatusError("GET", apiURL, resp.StatusCode, data)
	}
	return data, nil
}

func (s *GraphSyncer) doJSON(ctx context.Context, method, apiURL string, body interface{}) ([]byte, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", s.auth)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, ecore.HTTPStatusError(method, apiURL, resp.StatusCode, data)
	}
	return data, nil
}

func (s *GraphSyncer) post(ctx context.Context, apiURL string, body interface{}) ([]byte, error) {
	return s.doJSON(ctx, "POST", apiURL, body)
}

func (s *GraphSyncer) put(ctx context.Context, apiURL string, body interface{}) ([]byte, error) {
	return s.doJSON(ctx, "PUT", apiURL, body)
}

// ---- Layer data ----

func (s *GraphSyncer) fetchLayerActors(ctx context.Context, layerID string) ([]layerActor, error) {
	var all []layerActor
	limit, offset := 50, 0
	for {
		u := fmt.Sprintf("%s/graph_layers/paginated/%s?type=nodes&limit=%d&offset=%d",
			s.baseURL, ecore.Seg(layerID), limit, offset)
		body, err := s.get(ctx, u)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []layerActor `json:"data"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse layer actors: %w (body: %.200s)", err, body)
		}
		all = append(all, page.Data...)
		// a short page is not the last: the server drops deleted elements after LIMIT
		if len(page.Data) == 0 {
			break
		}
		offset += limit
	}
	return all, nil
}

func (s *GraphSyncer) fetchLayerEdges(ctx context.Context, layerID string) ([]layerEdge, error) {
	var all []layerEdge
	limit, offset := 50, 0
	for {
		u := fmt.Sprintf("%s/graph_layers/paginated/%s?type=edges&limit=%d&offset=%d",
			s.baseURL, ecore.Seg(layerID), limit, offset)
		body, err := s.get(ctx, u)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []layerEdge `json:"data"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse layer edges: %w (body: %.200s)", err, body)
		}
		all = append(all, page.Data...)
		// a short page is not the last: the server drops deleted elements after LIMIT
		if len(page.Data) == 0 {
			break
		}
		offset += limit
	}
	return all, nil
}

// ---- Per-instance cache helpers ----

// cacheActorFormIDFromResult parses a createActor/getActor response and stores
// the UUID→formId mapping in the workspace cache.
func (s *GraphSyncer) cacheActorFormIDFromResult(responseText string) {
	var resp struct {
		Data struct {
			ID     string                 `json:"id"`
			FormID int                    `json:"formId"`
			Data   map[string]interface{} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(responseText), &resp); err != nil || resp.Data.ID == "" {
		return
	}
	formID := 0
	for key := range resp.Data.Data {
		if !strings.HasPrefix(key, "__form__") {
			continue
		}
		rest := strings.TrimPrefix(key, "__form__")
		if idx := strings.Index(rest, ":"); idx > 0 {
			if fid := toInt(rest[:idx]); fid != 0 {
				formID = fid
				break
			}
		}
	}
	if formID == 0 {
		formID = resp.Data.FormID
	}
	if formID == 0 {
		return
	}
	s.cache.mu.Lock()
	s.cache.actorFormIDs[resp.Data.ID] = formID
	s.cache.mu.Unlock()
}

// overrideActorFormID corrects the cached formId for an actor to the original
// child formId (needed when the actor was stored under its parent formId).
func (s *GraphSyncer) overrideActorFormID(responseText string, childFormID int) {
	var resp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(responseText), &resp); err != nil || resp.Data.ID == "" {
		return
	}
	s.cache.mu.Lock()
	s.cache.actorFormIDs[resp.Data.ID] = childFormID
	s.cache.mu.Unlock()
}

func (s *GraphSyncer) buildFormNameIDCache(forms []SysFormItem) {
	// called while holding s.cache.mu (write) — no extra locking needed
	for k := range s.cache.formNameToID {
		delete(s.cache.formNameToID, k)
	}
	for k := range s.cache.formIDToName {
		delete(s.cache.formIDToName, k)
	}
	var walk func([]SysFormItem)
	walk = func(items []SysFormItem) {
		for _, item := range items {
			if item.Title != "" && item.ID != 0 {
				s.cache.formNameToID[item.Title] = item.ID
				s.cache.formIDToName[item.ID] = item.Title
			}
			walk(item.Childs)
		}
	}
	walk(forms)
}

func (s *GraphSyncer) resolveFormNameToID(name string) int {
	s.cache.mu.RLock()
	id := s.cache.formNameToID[name]
	s.cache.mu.RUnlock()
	return id
}

// ---- Form / edge-type data ----

func (s *GraphSyncer) fetchFormFieldValues(ctx context.Context, formID int) (map[string]interface{}, error) {
	s.cache.mu.RLock()
	cached := s.cache.formFields[formID]
	s.cache.mu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	u := fmt.Sprintf("%s/forms/%d", s.baseURL, formID)
	data, err := s.get(ctx, u)
	if err != nil {
		return nil, err
	}

	var apiResult struct {
		Data struct {
			Form struct {
				PictureBase64 string `json:"pictureBase64"`
				Sections      []struct {
					Content []struct {
						ID    string      `json:"id"`
						Value interface{} `json:"value"`
					} `json:"content"`
				} `json:"sections"`
			} `json:"form"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &apiResult); err != nil {
		return nil, fmt.Errorf("failed to parse /forms/%d response: %w", formID, err)
	}

	fields := map[string]interface{}{}
	for _, sec := range apiResult.Data.Form.Sections {
		for _, f := range sec.Content {
			value := f.Value
			if f.ID == "view" {
				if str, ok := value.(string); ok && str != "" {
					var parsed interface{}
					if jsonErr := json.Unmarshal([]byte(str), &parsed); jsonErr == nil {
						value = parsed
					}
				}
			}
			fields[f.ID] = value
		}
	}
	if apiResult.Data.Form.PictureBase64 != "" {
		fields["pictureBase64"] = apiResult.Data.Form.PictureBase64
	}

	s.cache.mu.Lock()
	s.cache.formFields[formID] = fields
	s.cache.mu.Unlock()
	return fields, nil
}

func (s *GraphSyncer) fetchHierarchyEdgeTypeID(ctx context.Context) (int, error) {
	s.cache.mu.RLock()
	cached := s.cache.edgeTypeID
	s.cache.mu.RUnlock()
	if cached != 0 {
		return cached, nil
	}

	u := fmt.Sprintf("%s/edge_types/%s", s.baseURL, ecore.Seg(s.workspaceID))
	data, err := s.get(ctx, u)
	if err != nil {
		return 0, err
	}
	var result struct {
		Data []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return 0, fmt.Errorf("failed to parse getEdgeTypes response: %w", err)
	}
	for _, et := range result.Data {
		if et.Name == "hierarchy" {
			s.cache.mu.Lock()
			s.cache.edgeTypeID = et.ID
			s.cache.mu.Unlock()
			return et.ID, nil
		}
	}
	return 0, fmt.Errorf("hierarchy edge type not found")
}

func (s *GraphSyncer) resolveActorFormID(ctx context.Context, actorID string) int {
	s.cache.mu.RLock()
	fid := s.cache.actorFormIDs[actorID]
	s.cache.mu.RUnlock()
	if fid != 0 {
		return fid
	}

	u := fmt.Sprintf("%s/actors/%s", s.baseURL, ecore.Seg(actorID))
	data, err := s.get(ctx, u)
	if err != nil {
		log.Printf("resolveActorFormID: getActor failed for %s: %v", actorID, err)
		return 0
	}
	s.cacheActorFormIDFromResult(string(data))

	s.cache.mu.RLock()
	fid = s.cache.actorFormIDs[actorID]
	s.cache.mu.RUnlock()
	return fid
}

// loadSysForms returns system forms for this workspace, fetching from the API
// on first call and reusing the cached result on subsequent calls.
func (s *GraphSyncer) loadSysForms(ctx context.Context) ([]SysFormItem, error) {
	s.cache.mu.RLock()
	loaded := s.cache.sysFormsLoaded
	forms := s.cache.sysForms
	s.cache.mu.RUnlock()
	if loaded {
		// Only successful loads are cached (see the write block below), so a cache
		// hit is always valid data — never a stale error left by a failed sibling.
		return forms, nil
	}

	u := fmt.Sprintf("%s/forms/templates/system/%s?formTypes=system", s.baseURL, ecore.Seg(s.workspaceID))
	data, err := s.get(ctx, u)
	if err != nil {
		// Do not cache a transient failure: leaving sysFormsLoaded false lets the
		// next call retry, instead of poisoning the workspace until process restart.
		return nil, fmt.Errorf("getSystemForms: %w", err)
	}

	var apiResult struct {
		Data []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
			ParentID    *int   `json:"parentId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &apiResult); err != nil {
		return nil, fmt.Errorf("parse system forms: %w", err)
	}

	allowedRootTitles := map[string]bool{
		"Graphs": true, "Layers": true, "FlowchartBlock": true, "Actor": true, "Null": true,
	}
	childrenOf := map[int][]SysFormItem{}
	var roots []SysFormItem
	for _, item := range apiResult.Data {
		form := SysFormItem{ID: item.ID, Title: item.Title, Description: item.Description}
		if item.ParentID == nil {
			if allowedRootTitles[item.Title] {
				roots = append(roots, form)
			}
		} else {
			childrenOf[*item.ParentID] = append(childrenOf[*item.ParentID], form)
		}
	}
	for i := range roots {
		if ch, ok := childrenOf[roots[i].ID]; ok {
			roots[i].Childs = ch
		}
	}

	s.cache.mu.Lock()
	if s.cache.sysFormsLoaded {
		// A concurrent goroutine populated the cache first; reuse its result
		// rather than overwriting it (and re-running buildFormNameIDCache).
		roots = s.cache.sysForms
	} else {
		s.cache.sysForms = roots
		s.cache.sysFormsLoaded = true
		s.buildFormNameIDCache(roots) // runs inside the write lock
	}
	s.cache.mu.Unlock()
	return roots, nil
}

// ---- Inject helpers ----

func (s *GraphSyncer) injectCreateActorData(ctx context.Context, args, queryParams map[string]interface{}) (int, error) {
	formID := toInt(queryParams["formId"])
	if formID == 0 {
		return 0, nil
	}

	fields, err := s.fetchFormFieldValues(ctx, formID)
	if err != nil {
		return 0, err
	}

	sysForms, sysErr := s.loadSysForms(ctx)
	if sysErr != nil || sysForms == nil {
		return 0, nil
	}

	parentID, isChild, found := findFormInTree(sysForms, formID, 0)
	if !found || !isChild {
		return 0, nil
	}

	autoData := make(map[string]interface{}, len(fields))
	for k, v := range fields {
		autoData[fmt.Sprintf("__form__%d:%s", formID, k)] = v
	}

	body := map[string]interface{}{}
	if bodyStr, ok := args["body"].(string); ok && bodyStr != "" {
		_ = json.Unmarshal([]byte(bodyStr), &body)
	}
	body["data"] = autoData

	newBody, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	args["body"] = string(newBody)
	queryParams["formId"] = strconv.Itoa(parentID)
	return formID, nil
}

func (s *GraphSyncer) injectManageLayerData(ctx context.Context, args map[string]interface{}) error {
	bodyStr, ok := args["body"].(string)
	if !ok || bodyStr == "" {
		return nil
	}
	var body []interface{}
	if err := json.Unmarshal([]byte(bodyStr), &body); err != nil {
		return nil
	}
	if len(body) == 0 {
		return nil
	}

	modified := false
	for _, raw := range body {
		item, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		data, ok := item["data"].(map[string]interface{})
		if !ok {
			continue
		}
		formID := toInt(data["id"])
		if formID == 0 {
			if actorID, ok := data["id"].(string); ok && actorID != "" {
				formID = s.resolveActorFormID(ctx, actorID)
			}
		}
		if formID == 0 {
			continue
		}
		fields, err := s.fetchFormFieldValues(ctx, formID)
		if err != nil {
			log.Printf("Warning: manageLayer failed to fetch form %d: %v", formID, err)
			continue
		}
		pictureBase64, ok := fields["pictureBase64"].(string)
		if !ok || pictureBase64 == "" {
			continue
		}
		areaPicture, _ := data["areaPicture"].(map[string]interface{})
		if areaPicture == nil {
			areaPicture = map[string]interface{}{}
		}
		areaPicture["img"] = pictureBase64
		areaPicture["type"] = "flowchart"

		var viewMap map[string]interface{}
		if viewRaw := fields["view"]; viewRaw != nil {
			viewMap, _ = viewRaw.(map[string]interface{})
		}
		if _, hasH := areaPicture["height"]; !hasH {
			if viewMap != nil {
				if sizeRaw, ok := viewMap["size"].(map[string]interface{}); ok {
					if h, ok := sizeRaw["h"]; ok {
						areaPicture["height"] = h
					}
					if w, ok := sizeRaw["w"]; ok {
						areaPicture["width"] = w
					}
				}
			}
		}
		data["areaPicture"] = areaPicture

		layerSettings := map[string]interface{}{
			"height": areaPicture["height"],
			"width":  areaPicture["width"],
		}
		if blockID, ok := fields["blockId"].(string); ok && blockID != "" {
			layerSettings["blockId"] = blockID
		}
		if viewMap != nil {
			if shape, ok := viewMap["shape"]; ok {
				layerSettings["shape"] = shape
			}
			if textFrame, ok := viewMap["textFrame"]; ok {
				layerSettings["textFrame"] = textFrame
			}
		}
		data["layerSettings"] = layerSettings
		modified = true
	}

	if modified {
		newBody, err := json.Marshal(body)
		if err != nil {
			return err
		}
		args["body"] = string(newBody)
	}
	return nil
}

func (s *GraphSyncer) injectMassLinkData(ctx context.Context, args map[string]interface{}) error {
	typeID, err := s.fetchHierarchyEdgeTypeID(ctx)
	if err != nil {
		return err
	}

	bodyStr, _ := args["body"].(string)
	var items []map[string]interface{}
	if bodyStr != "" {
		if err := json.Unmarshal([]byte(bodyStr), &items); err != nil {
			return fmt.Errorf("massLink body is not a JSON array: %w", err)
		}
	}

	changed := false
	for i, item := range items {
		if _, hasTypeID := item["edgeTypeId"]; !hasTypeID {
			items[i]["edgeTypeId"] = typeID
			changed = true
		}
	}

	if changed || bodyStr == "" {
		newBody, err := json.Marshal(items)
		if err != nil {
			return err
		}
		args["body"] = string(newBody)
	}
	return nil
}

// ---- API mutations ----

func (s *GraphSyncer) createGraphActor(ctx context.Context, a GraphActor) (string, error) {
	formID := a.FormID
	if a.FormName != "" {
		if _, loadErr := s.loadSysForms(ctx); loadErr != nil {
			return "", fmt.Errorf("load sys forms: %w", loadErr)
		}
		if id := s.resolveFormNameToID(a.FormName); id != 0 {
			formID = id
		} else {
			return "", fmt.Errorf("form name %q not found", a.FormName)
		}
	}
	if formID == 0 {
		return "", fmt.Errorf("actor %q: formId or formName required", a.Title)
	}

	body := map[string]interface{}{
		"title":       a.Title,
		"description": a.Description,
		"color":       a.Color,
		"picture":     a.Picture,
	}
	// The API requires a data object on create ("body must have required
	// property 'data'"), so an actor without fields in the file sends {}.
	if a.Data != nil {
		body["data"] = a.Data
	} else {
		body["data"] = map[string]interface{}{}
	}
	omitEmptyFields(body)

	bodyBytes, _ := json.Marshal(body)
	actorArgs := map[string]interface{}{"body": string(bodyBytes)}
	qp := map[string]interface{}{"formId": float64(formID)}

	childFormID, injErr := s.injectCreateActorData(ctx, actorArgs, qp)
	if injErr != nil {
		log.Printf("Warning: syncGraph createActor data injection: %v", injErr)
	}

	finalFormID := toInt(qp["formId"])
	if finalFormID == 0 {
		finalFormID = formID
	}
	// Mirror the createActor guard: a Dashboards (chart) actor cannot be built by
	// hand — only createChart wires up the companion ActorFilters actor, the layer
	// expand and account inheritance, so a graph-file dashboard renders "Something
	// went wrong". Reject it here too (pushGraphFile would otherwise bypass the tool).
	if s.isDashboardFormID(ctx, finalFormID) {
		return "", fmt.Errorf("actor %q is a Dashboards (chart) actor — create charts with the createChart tool, "+
			"not via pushGraphFile: a hand-built data.source renders \"Something went wrong\" in the UI", a.Title)
	}
	var bodyToSend interface{}
	if bodyStr, ok := actorArgs["body"].(string); ok {
		var m map[string]interface{}
		_ = json.Unmarshal([]byte(bodyStr), &m)
		bodyToSend = m
	}

	u := fmt.Sprintf("%s/actors/actor/%d", s.baseURL, finalFormID)
	respBytes, err := s.post(ctx, u, bodyToSend)
	if err != nil {
		return "", err
	}

	responseText := string(respBytes)
	s.cacheActorFormIDFromResult(responseText)
	if childFormID != 0 {
		s.overrideActorFormID(responseText, childFormID)
	}

	var resp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if jsonErr := json.Unmarshal(respBytes, &resp); jsonErr == nil && resp.Data.ID != "" {
		return resp.Data.ID, nil
	}
	return "", fmt.Errorf("createActor: no ID in response (%.200s)", responseText)
}

func (s *GraphSyncer) updateGraphActor(ctx context.Context, sa layerActor, fa GraphActor) (bool, error) {
	if sa.Title == fa.Title && sa.Description == fa.Description && sa.Color == fa.Color && sa.Picture == fa.Picture {
		return false, nil
	}

	body := map[string]interface{}{
		"title":       fa.Title,
		"description": fa.Description,
		"color":       fa.Color,
		"picture":     fa.Picture,
	}
	if fa.Data != nil {
		body["data"] = fa.Data
	}

	childFormID := formIDFromLayerActor(sa)
	// Mirror the updateActor guard: never hand-write a Dashboards chart's
	// data.source (metadata-only edits are fine). pushGraphFile would otherwise
	// bypass the tool and inject a chart config that renders "Something went wrong".
	if dashboardSourceHasContent(fa.Data) && s.isDashboardFormID(ctx, childFormID) {
		return false, fmt.Errorf("actor %q is a Dashboards (chart) actor — its data.source cannot be hand-written "+
			"via pushGraphFile; reconfigure an existing chart with the updateChart tool (createChart builds a new one)", fa.Title)
	}
	apiFormID := childFormID
	if sysForms, sysErr := s.loadSysForms(ctx); sysErr == nil && sysForms != nil {
		if parentID, isChild, found := findFormInTree(sysForms, childFormID, 0); found && isChild {
			apiFormID = parentID
		}
	}

	u := fmt.Sprintf("%s/actors/actor/%d/%s?replaceEmpty=false", s.baseURL, apiFormID, ecore.Seg(sa.ID))
	if _, err := s.put(ctx, u, body); err != nil {
		return false, err
	}
	return true, nil
}

// callManageLayer sends the items in batches and returns the laId the server
// assigned to every node it placed (actor UUID → laId), read from each batch's
// `data.nodesMap`. That is the authoritative source for a new node's laId: it
// comes from the INSERT itself, unlike a later paginated re-read, which may hit
// a replica that has not caught up yet.
func (s *GraphSyncer) callManageLayer(ctx context.Context, layerID string, items []manageLayerItem) (map[string]int, error) {
	placed := map[string]int{}
	const batchSize = 50
	for i := 0; i < len(items); i += batchSize {
		end := i + batchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[i:end]

		batchBytes, _ := json.Marshal(batch)
		innerArgs := map[string]interface{}{"body": string(batchBytes)}
		if injErr := s.injectManageLayerData(ctx, innerArgs); injErr != nil {
			log.Printf("Warning: callManageLayer injectManageLayerData: %v", injErr)
		}

		var bodyToSend interface{}
		if bodyStr, ok := innerArgs["body"].(string); ok {
			var arr []interface{}
			_ = json.Unmarshal([]byte(bodyStr), &arr)
			bodyToSend = arr
		}

		u := fmt.Sprintf("%s/graph_layers/actors/%s", s.baseURL, ecore.Seg(layerID))
		respBytes, err := s.post(ctx, u, bodyToSend)
		if err != nil {
			return placed, fmt.Errorf("manageLayer batch %d: %w", i/batchSize, err)
		}
		var resp struct {
			Data struct {
				NodesMap []struct {
					LaID    flexInt `json:"laId"`
					ActorID string  `json:"actorId"`
				} `json:"nodesMap"`
			} `json:"data"`
		}
		// A response without nodesMap is not an error: the caller falls back to
		// re-reading the layer for any laId it still misses.
		if json.Unmarshal(respBytes, &resp) == nil {
			for _, n := range resp.Data.NodesMap {
				if n.ActorID != "" && n.LaID != 0 {
					placed[n.ActorID] = int(n.LaID)
				}
			}
		}
	}
	return placed, nil
}

func (s *GraphSyncer) updatePositions(ctx context.Context, layerID string, updates []map[string]interface{}) error {
	if len(updates) == 0 {
		return nil
	}
	// The /graph_layers/actors/{layerId} PUT endpoint takes a bare JSON array as
	// its body (Fastify body schema `type: array`, items validated against
	// actorPosition) — the same contract the declarative `updateLayerPositions`
	// tool uses via InBodyRoot. The schema declares `id` as a string (the laId),
	// so we send it as a string to match the contract. Wrapping the array as
	// {"items": [...]} is rejected with 400 "body must be array". Normalise the id
	// type here so callers can keep passing whatever they already had.
	normalised := make([]map[string]interface{}, 0, len(updates))
	for _, u := range updates {
		item := make(map[string]interface{}, len(u))
		for k, v := range u {
			if k == "id" {
				switch tv := v.(type) {
				case int:
					item[k] = fmt.Sprintf("%d", tv)
				case int64:
					item[k] = fmt.Sprintf("%d", tv)
				case float64:
					item[k] = fmt.Sprintf("%d", int64(tv))
				case string:
					item[k] = tv
				default:
					item[k] = fmt.Sprintf("%v", tv)
				}
			} else {
				item[k] = v
			}
		}
		normalised = append(normalised, item)
	}
	const batchSize = 100
	for i := 0; i < len(normalised); i += batchSize {
		end := i + batchSize
		if end > len(normalised) {
			end = len(normalised)
		}
		batch := normalised[i:end]
		u := fmt.Sprintf("%s/graph_layers/actors/%s", s.baseURL, ecore.Seg(layerID))
		if _, err := s.put(ctx, u, batch); err != nil {
			return fmt.Errorf("updatePositions batch %d: %w", i/batchSize, err)
		}
	}
	return nil
}

// createEdgeLink creates (or finds) the link srcUUID→tgtUUID and returns its id.
// inverted reports that the backend answered with an existing link stored in the
// opposite direction (it dedups hierarchy links across directions), in which
// case the edge's own source is tgtUUID — the placement must follow the link.
func (s *GraphSyncer) createEdgeLink(ctx context.Context, srcUUID, tgtUUID string) (linkID string, inverted bool, err error) {
	linkID, gotSrc, gotTgt, err := s.postEdgeLink(ctx, srcUUID, tgtUUID)
	if err != nil {
		return "", false, err
	}
	return linkID, srcUUID != tgtUUID && gotSrc == tgtUUID && gotTgt == srcUUID, nil
}

func (s *GraphSyncer) postEdgeLink(ctx context.Context, srcUUID, tgtUUID string) (linkID, gotSrc, gotTgt string, err error) {
	links := []map[string]interface{}{
		{"source": srcUUID, "target": tgtUUID},
	}
	linksBytes, _ := json.Marshal(links)
	innerArgs := map[string]interface{}{"body": string(linksBytes)}
	if injErr := s.injectMassLinkData(ctx, innerArgs); injErr != nil {
		return "", "", "", fmt.Errorf("inject massLink data: %w", injErr)
	}

	var bodyToSend interface{}
	if bodyStr, ok := innerArgs["body"].(string); ok {
		var arr []interface{}
		_ = json.Unmarshal([]byte(bodyStr), &arr)
		bodyToSend = arr
	}

	u := fmt.Sprintf("%s/actors/mass_links/%s", s.baseURL, ecore.Seg(s.workspaceID))
	respBytes, err := s.post(ctx, u, bodyToSend)
	if err != nil {
		return "", "", "", err
	}

	var resp struct {
		Data []struct {
			Error bool `json:"error"`
			Data  struct {
				ID     string `json:"id"`
				Source string `json:"source"`
				Target string `json:"target"`
			} `json:"data"`
		} `json:"data"`
	}
	// Guard on !Error: a per-item failure must not be read as a created edge even
	// if the backend echoes back an ID, or the graph would record a ghost link.
	if jsonErr := json.Unmarshal(respBytes, &resp); jsonErr == nil && len(resp.Data) > 0 && !resp.Data[0].Error && resp.Data[0].Data.ID != "" {
		d := resp.Data[0].Data
		return d.ID, d.Source, d.Target, nil
	}
	return "", "", "", fmt.Errorf("massLink: no link ID in response")
}

// ---- Main sync logic ----

func (s *GraphSyncer) pushGraph(ctx context.Context, graph GraphFile, layerID string) (PushGraphResult, error) {
	var result PushGraphResult

	if graph.LayerID == "" {
		graph.LayerID = layerID
	}
	result.LayerID = graph.LayerID

	// Partial update mode: triggered when any actor or edge has an explicit action field.
	// In this mode server elements not listed in the file are left untouched.
	partialMode := false
	for _, a := range graph.Actors {
		if a.Action != "" {
			partialMode = true
			break
		}
	}
	if !partialMode {
		for _, e := range graph.Edges {
			if e.Action != "" {
				partialMode = true
				break
			}
		}
	}

	serverActors, err := s.fetchLayerActors(ctx, graph.LayerID)
	if err != nil {
		return result, fmt.Errorf("fetch layer actors: %w", err)
	}
	serverEdges, err := s.fetchLayerEdges(ctx, graph.LayerID)
	if err != nil {
		return result, fmt.Errorf("fetch layer edges: %w", err)
	}

	serverActorByUUID := make(map[string]layerActor, len(serverActors))
	for _, a := range serverActors {
		serverActorByUUID[a.ID] = a
	}
	type edgePair struct{ src, tgt string }
	serverEdgeByPair := make(map[edgePair]layerEdge, len(serverEdges))
	for _, e := range serverEdges {
		serverEdgeByPair[edgePair{e.Source, e.Target}] = e
	}

	idMap := make(map[string]string, len(graph.Actors))
	fileUUIDs := make(map[string]bool, len(graph.Actors))
	replacedUUIDs := make(map[string]bool)

	var nodeManageItems []manageLayerItem
	var posUpdates []map[string]interface{}

	for i := range graph.Actors {
		a := &graph.Actors[i]
		origID := a.ID

		if partialMode && a.Action == "del" {
			if ecore.IsUUID(origID) {
				if sa, onLayer := serverActorByUUID[origID]; onLayer {
					var item manageLayerItem
					item.Action = "delete"
					item.Data.ID = origID
					item.Data.Type = "node"
					item.Data.LaID = sa.LaID
					nodeManageItems = append(nodeManageItems, item)
					result.ActorsDeleted++
				}
			}
			continue
		}

		if ecore.IsUUID(origID) {
			idMap[origID] = origID
			fileUUIDs[origID] = true

			sa, onLayer := serverActorByUUID[origID]
			if onLayer {
				fileFormID := a.FormID
				if a.FormName != "" {
					if _, loadErr := s.loadSysForms(ctx); loadErr == nil {
						if id := s.resolveFormNameToID(a.FormName); id != 0 {
							fileFormID = id
						}
					}
				}
				serverFormID := formIDFromLayerActor(sa)

				if fileFormID != 0 && serverFormID != 0 && fileFormID != serverFormID {
					var delItem manageLayerItem
					delItem.Action = "delete"
					delItem.Data.ID = origID
					delItem.Data.Type = "node"
					delItem.Data.LaID = sa.LaID
					nodeManageItems = append(nodeManageItems, delItem)
					replacedUUIDs[origID] = true

					serverUUID, createErr := s.createGraphActor(ctx, *a)
					if createErr != nil {
						return result, fmt.Errorf("recreate actor %q (formId %d→%d): %w",
							a.Title, serverFormID, fileFormID, createErr)
					}
					idMap[origID] = serverUUID
					a.ID = serverUUID
					fileUUIDs[serverUUID] = true
					if result.Changes == nil {
						result.Changes = map[string]string{}
					}
					result.Changes[origID] = serverUUID

					var addItem manageLayerItem
					addItem.Action = "create"
					addItem.Data.ID = serverUUID
					addItem.Data.Type = "node"
					addItem.Data.Position = &layerPosition{X: a.Position.X, Y: a.Position.Y}
					nodeManageItems = append(nodeManageItems, addItem)
					result.ActorsRecreated++
				} else {
					changed, updateErr := s.updateGraphActor(ctx, sa, *a)
					if updateErr != nil {
						log.Printf("Warning: update actor %s: %v", origID, updateErr)
					}
					if changed {
						result.ActorsUpdated++
					} else {
						result.ActorsUnchanged++
					}
					// Compare on pong's 50px grid: the server stores snapped
					// coordinates, so a raw YAML value like x:130 is kept as 150.
					// Comparing raw-vs-snapped flagged every such node as changed,
					// resent it, and — since its snapped target equals its current
					// cell — tripped the occupied-cell check, failing the batch.
					if snapCoord(int(sa.Position.X)) != snapCoord(a.Position.X) ||
						snapCoord(int(sa.Position.Y)) != snapCoord(a.Position.Y) {
						posUpdates = append(posUpdates, map[string]interface{}{
							"id":       sa.LaID,
							"position": map[string]int{"x": a.Position.X, "y": a.Position.Y},
						})
					}
				}
			} else {
				var item manageLayerItem
				item.Action = "create"
				item.Data.ID = origID
				item.Data.Type = "node"
				item.Data.Position = &layerPosition{X: a.Position.X, Y: a.Position.Y}
				nodeManageItems = append(nodeManageItems, item)
				result.ActorsCreated++
			}
		} else {
			serverUUID, createErr := s.createGraphActor(ctx, *a)
			if createErr != nil {
				return result, fmt.Errorf("create actor %q: %w", a.Title, createErr)
			}
			idMap[origID] = serverUUID
			a.ID = serverUUID
			fileUUIDs[serverUUID] = true
			if result.Changes == nil {
				result.Changes = map[string]string{}
			}
			result.Changes[origID] = serverUUID

			var item manageLayerItem
			item.Action = "create"
			item.Data.ID = serverUUID
			item.Data.Type = "node"
			item.Data.Position = &layerPosition{X: a.Position.X, Y: a.Position.Y}
			nodeManageItems = append(nodeManageItems, item)
			result.ActorsCreated++
		}
	}

	// In full sync mode delete server actors not present in the file.
	if !partialMode {
		for _, sa := range serverActors {
			if !fileUUIDs[sa.ID] && !replacedUUIDs[sa.ID] {
				var item manageLayerItem
				item.Action = "delete"
				item.Data.ID = sa.ID
				item.Data.Type = "node"
				item.Data.LaID = sa.LaID
				nodeManageItems = append(nodeManageItems, item)
				result.ActorsDeleted++
			}
		}
	}

	// laIDByUUID: the layer placement of every node after the node pass. Start
	// from what was on the layer, drop what this push removes, then add the laIds
	// the manage response reports for the nodes it placed.
	laIDByUUID := make(map[string]int, len(serverActors)+len(nodeManageItems))
	for _, a := range serverActors {
		laIDByUUID[a.ID] = a.LaID
	}
	for _, it := range nodeManageItems {
		if it.Action == "delete" {
			delete(laIDByUUID, it.Data.ID)
		}
	}
	if len(nodeManageItems) > 0 {
		placed, err := s.callManageLayer(ctx, graph.LayerID, nodeManageItems)
		if err != nil {
			return result, fmt.Errorf("manageLayer nodes: %w", err)
		}
		for id, laID := range placed {
			laIDByUUID[id] = laID
		}
	}

	if len(posUpdates) > 0 {
		if posErr := s.updatePositions(ctx, graph.LayerID, posUpdates); posErr != nil {
			// Surface the failure in the result, not only in the log: a swallowed
			// warning here is exactly what let the {"items":…} body-shape bug ship
			// unnoticed — the push reported success while no position was applied.
			log.Printf("Warning: update positions: %v", posErr)
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("positions not applied: %v", posErr))
		}
	}

	// Remap edge references to resolved server UUIDs, then marshal updated YAML.
	for i := range graph.Edges {
		if uuid, ok := idMap[graph.Edges[i].Source]; ok {
			graph.Edges[i].Source = uuid
		}
		if uuid, ok := idMap[graph.Edges[i].Target]; ok {
			graph.Edges[i].Target = uuid
		}
	}
	result.UpdatedGraph = graph

	// Fallback only: when an endpoint of an edge that still has to be placed has
	// no laId yet (the manage response carried no nodesMap, or the actor is
	// expected on the layer but was not in the first read), re-read the layer.
	// Known laIds are kept — the re-read may lag behind the writes above.
	needsReread := false
	for _, e := range graph.Edges {
		if partialMode && e.Action == "del" {
			continue
		}
		if _, exists := serverEdgeByPair[edgePair{e.Source, e.Target}]; exists {
			continue
		}
		if laIDByUUID[e.Source] == 0 || laIDByUUID[e.Target] == 0 {
			needsReread = true
			break
		}
	}
	if needsReread {
		updatedActors, err := s.fetchLayerActors(ctx, graph.LayerID)
		if err != nil {
			return result, fmt.Errorf("re-fetch layer actors: %w", err)
		}
		for _, a := range updatedActors {
			if laIDByUUID[a.ID] == 0 {
				laIDByUUID[a.ID] = a.LaID
			}
		}
	}

	var edgeManageItems []manageLayerItem
	var notPlaced []string
	fileEdgePairs := make(map[edgePair]bool, len(graph.Edges))

	for _, e := range graph.Edges {
		srcUUID := idMap[e.Source]
		if srcUUID == "" {
			srcUUID = e.Source
		}
		tgtUUID := idMap[e.Target]
		if tgtUUID == "" {
			tgtUUID = e.Target
		}
		pair := edgePair{srcUUID, tgtUUID}

		if partialMode && e.Action == "del" {
			if se, exists := serverEdgeByPair[pair]; exists {
				var item manageLayerItem
				item.Action = "delete"
				item.Data.ID = se.ID
				item.Data.Type = "edge"
				item.Data.LaID = se.LaID
				edgeManageItems = append(edgeManageItems, item)
				result.EdgesDeleted++
			}
			continue
		}

		if fileEdgePairs[pair] {
			continue // listed twice in the file: a second placement would draw a duplicate line
		}
		fileEdgePairs[pair] = true

		if _, exists := serverEdgeByPair[pair]; !exists {
			linkID, inverted, linkErr := s.createEdgeLink(ctx, srcUUID, tgtUUID)
			if linkErr != nil {
				return result, fmt.Errorf("create link %s→%s: %w", srcUUID, tgtUUID, linkErr)
			}
			srcLaID := laIDByUUID[srcUUID]
			tgtLaID := laIDByUUID[tgtUUID]
			if srcLaID != 0 && tgtLaID != 0 {
				if inverted {
					// The backend returned an existing link stored target→source;
					// laIdSource must be the placement of the link's own source.
					srcLaID, tgtLaID = tgtLaID, srcLaID
				}
				var item manageLayerItem
				item.Action = "create"
				item.Data.ID = linkID
				item.Data.Type = "edge"
				item.Data.LaIDSrc = srcLaID
				item.Data.LaIDTgt = tgtLaID
				edgeManageItems = append(edgeManageItems, item)
				result.EdgesCreated++
			} else {
				// The link relationship was created server-side, but at least one
				// endpoint is not placed on this layer (laId == 0), so it can't be
				// drawn on the canvas. Don't count it as a placed edge, and say so
				// in the result — a log line alone loses the edge silently.
				log.Printf("Warning: edge %s→%s created but not placed on layer (missing laId: src=%d tgt=%d)", srcUUID, tgtUUID, srcLaID, tgtLaID)
				missing := "source and target"
				switch {
				case srcLaID != 0:
					missing = "target"
				case tgtLaID != 0:
					missing = "source"
				}
				notPlaced = append(notPlaced, fmt.Sprintf("%s→%s (%s not on the layer)", srcUUID, tgtUUID, missing))
			}
		}
	}
	if len(notPlaced) > 0 {
		result.EdgesNotPlaced = len(notPlaced)
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"%d edge(s) were created as links but are NOT drawn on the layer, because an endpoint actor is not placed on it: %s. "+
				"Add the missing actor to `actors:` (with a position) and push again.",
			len(notPlaced), strings.Join(notPlaced, "; ")))
	}

	// A file without an `edges:` key does not manage the layer's edges: reading
	// it as "the layer has no edges" would delete every edge on it — whether the
	// key was left out or misspelled (`links:`). Only `edges: []` removes them.
	edgesAuthoritative := graph.managesEdges()
	if len(graph.unknownKeys) > 0 {
		msg := fmt.Sprintf("unknown top-level key(s) ignored: %s — a graph file has only `layerId`, `actors` and `edges`",
			strings.Join(graph.unknownKeys, ", "))
		if !graph.hasEdgesKey {
			msg += "; if one of them is the edge list, rename it to `edges:`"
		}
		result.Warnings = append(result.Warnings, msg)
	}
	if !edgesAuthoritative && !partialMode && len(serverEdges) > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"the file has no `edges:` key, so the layer's %d existing edge placement(s) were left untouched — "+
				"list the edges under `edges:` to manage them, or write `edges: []` to remove them all", len(serverEdges)))
	}
	// Full-sync files only: a partial file (action: …) legitimately lists a few
	// actors to update without restating the layer's edges.
	// Not when the file leaves existing layer edges alone: they do connect the
	// actors, and the warning above already says what happened.
	keptLayerEdges := !edgesAuthoritative && len(serverEdges) > 0
	if liveActors := countLiveActors(graph.Actors); !partialMode && !keptLayerEdges && liveActors >= 2 && len(graph.Edges) == 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"the file has %d actors and no edges — nothing connects them. If this is meant to be a graph, "+
				"add an `edges:` list of {source, target} items and push again.", liveActors))
	}

	// In full sync mode delete server edges not present in the file.
	if !partialMode && edgesAuthoritative {
		for _, se := range serverEdges {
			pair := edgePair{se.Source, se.Target}
			if !fileEdgePairs[pair] {
				var item manageLayerItem
				item.Action = "delete"
				item.Data.ID = se.ID
				item.Data.Type = "edge"
				item.Data.LaID = se.LaID
				edgeManageItems = append(edgeManageItems, item)
				result.EdgesDeleted++
			}
		}
	}

	if len(edgeManageItems) > 0 {
		if _, err := s.callManageLayer(ctx, graph.LayerID, edgeManageItems); err != nil {
			return result, fmt.Errorf("manageLayer edges: %w", err)
		}
	}

	return result, nil
}

// countLiveActors counts the actors the file keeps (everything but action: del).
func countLiveActors(actors []GraphActor) int {
	n := 0
	for _, a := range actors {
		if a.Action != "del" {
			n++
		}
	}
	return n
}
