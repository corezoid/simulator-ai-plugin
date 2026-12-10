package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
)

// This file is the read-only half of shareGraph: it resolves what a share of a
// Graphs root (or of one layer) reaches, who owns each reached actor, and what
// the grantee already holds there. Nothing here writes.

const (
	// layerPageLimit is the page-size cap of /graph_layers/paginated.
	layerPageLimit = 50
	// linkedPageLimit is the page size used on /graph/linked and /graph/actor_links.
	linkedPageLimit = 200
	// maxObjects bounds one share. A larger graph is refused: the preflight
	// would take hundreds of requests and the blast radius is too wide to
	// approve from a single summary.
	maxObjects = 5000

	// nodeFilter keeps only the fields the preflight reads. Without it every
	// node carries its whole form data.
	nodeFilter = "id,accId,title,formId,formTitle,formType,ownerId,owner,access,defaultAccess,privs,accessDenied,laId"

	formTypeSystem = "system"

	kindGraph = "graph"
	kindLayer = "layer"
	kindNode  = "node"
)

// errTooLarge is returned when a graph holds more objects than maxObjects.
var errTooLarge = errors.New("graph too large")

// optInt is a JSON integer that may be a number, a numeric string, null or
// absent. Valid is false for the last two.
type optInt struct {
	N     int
	Valid bool
}

func (o *optInt) UnmarshalJSON(b []byte) error {
	*o = optInt{}
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil //nolint:nilerr // an unreadable id is an unknown id, not a broken response
	}
	o.N, o.Valid = int(math.Round(f)), true
	return nil
}

// privs is the view/modify/remove triple a Graph/Layer cascade carries.
type privs struct {
	View   bool `json:"view"`
	Modify bool `json:"modify"`
	Remove bool `json:"remove"`
}

// accessRule is one row of an actor's `access` list.
type accessRule struct {
	UserID   optInt `json:"userId"`
	SaID     optInt `json:"saId"`
	UserType string `json:"userType"`
	Privs    struct {
		privs
		Sign    bool `json:"sign"`
		Ds      bool `json:"ds"`
		Execute bool `json:"execute"`
	} `json:"privs"`
	ReactionOrders json.RawMessage `json:"reactionOrders"`
}

// staleOrders reports whether the rule stores a reaction order object without
// any positive value. The worker writes such an order back as NULL, and its
// upsert treats NULL as different from the stored object, so the row is
// rewritten (and its owner e-mailed) although no privilege changes.
func (r *accessRule) staleOrders() bool {
	raw := strings.TrimSpace(string(r.ReactionOrders))
	if raw == "" || raw == "null" {
		return false
	}
	var o struct {
		Sign    float64 `json:"sign"`
		Ds      float64 `json:"ds"`
		Execute float64 `json:"execute"`
	}
	if json.Unmarshal([]byte(raw), &o) != nil {
		return true
	}
	return o.Sign <= 0 && o.Ds <= 0 && o.Execute <= 0
}

// apiNode is an actor as the layer / graph / actor routes return it.
type apiNode struct {
	AccID     string `json:"accId"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	FormTitle string `json:"formTitle"`
	FormType  string `json:"formType"`
	OwnerID   optInt `json:"ownerId"`
	Owner     *struct {
		Nick string `json:"nick"`
	} `json:"owner"`
	Access *[]accessRule `json:"access"`
	// DefaultAccess holds the rules on "all actors of this actor's form".
	DefaultAccess *[]accessRule `json:"defaultAccess"`
	Privs         *privs        `json:"privs"`
	AccessDenied  bool          `json:"accessDenied"`
}

// grantee is who the share is for: exactly one of the two ids is set.
type grantee struct {
	UserID  int
	GroupID int
}

func (g grantee) isGroup() bool { return g.GroupID != 0 }

// matches reports whether an access row belongs to the grantee. A group's row
// carries the group id as saId and userType "group".
func (g grantee) matches(r *accessRule) bool {
	if g.isGroup() {
		return r.UserType == "group" && r.SaID.Valid && r.SaID.N == g.GroupID
	}
	return r.UserID.Valid && r.UserID.N == g.UserID
}

// object is one actor a share reaches: the root, a layer, or a placed actor.
type object struct {
	ID      string
	Title   string
	Kind    string // kindGraph | kindLayer | kindNode
	LayerID string // the layer a node was found on
	Owner   optInt
	// OwnerNick is the owner's display name, when the response carries it.
	OwnerNick string
	// FormRules are the form-wide rules ("all actors of this form") the actor
	// reports; FormRulesKnown is false when it reported none at all.
	FormRules      []accessRule
	FormRulesKnown bool
	// AccessKnown is false when the response carried no access list, so the
	// grantee's current rule cannot be read.
	AccessKnown bool
	All         []accessRule // every rule on the object, for other grantees
	Rule        *accessRule  // the grantee's current rule, nil when none
	CallerPrivs *privs       // the caller's own privileges, nil when not reported
}

// gap is something inside the graph that a share does not reach.
type gap struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type layerInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	NodeCount int    `json:"nodeCount"`
}

// snapshot is everything one read pass found.
type snapshot struct {
	Root    object
	Layers  []layerInfo
	Objects []object // root first, then layers, then placed actors; unique by id
	Gaps    []gap
	// Incomplete lists what could not be read. The backend may still cascade
	// into it, so a share is never applied while this is non-empty.
	Incomplete []gap
	// Skipped lists what the caller has no access to when the caller is known
	// not to own the workspace: the worker passes over exactly those objects,
	// so they are reported rather than treated as unknown.
	Skipped []gap
}

// unreadable files a part of the graph that could not be read. A 403 for a
// caller who is known not to be the workspace owner is a predicted skip — the
// worker leaves such an object and everything below it alone. Anything else
// (the workspace owner, whom the worker never skips; an unknown role; a 5xx)
// leaves the graph incompletely known.
func (snap *snapshot) unreadable(g gap, err error, nonOwner bool) {
	if nonOwner && ecore.HTTPStatusOf(err) == 403 {
		g.Reason = "you have no access to it, so the backend passes over it and whatever is inside it"
		snap.Skipped = append(snap.Skipped, g)
		return
	}
	snap.Incomplete = append(snap.Incomplete, g)
}

// formClip is the most the form-wide rules can add to the caller's clip. The
// worker takes a form-wide rule into the clip only when its subject is the
// sharer or one of the sharer's groups — never the system user (id 0) that
// holds a system form's default rule, and never another person. Which groups
// the caller is in cannot be read here, so every group rule is taken as
// possibly theirs; a user rule counts when it is the caller's, or when the
// caller is not identified.
func (o *object) formClip(who caller) privs {
	if !o.FormRulesKnown {
		return privs{View: true, Modify: true, Remove: true}
	}
	var out privs
	for i := range o.FormRules {
		r := &o.FormRules[i]
		switch {
		case r.UserType == "system" || (r.UserID.Valid && r.UserID.N == 0):
			continue
		case r.UserType == "group":
		case who.Source == "token" && (!r.UserID.Valid || r.UserID.N != who.UserID):
			continue
		}
		out = privs{View: out.View || r.Privs.View, Modify: out.Modify || r.Privs.Modify, Remove: out.Remove || r.Privs.Remove}
	}
	return out
}

// ruleFor returns the rule the object stores for g, or nil.
func (o *object) ruleFor(g grantee) *accessRule {
	for i := range o.All {
		if g.matches(&o.All[i]) {
			return &o.All[i]
		}
	}
	return nil
}

func newObject(n *apiNode, kind, layerID string, g grantee) object {
	o := object{
		ID: n.ID, Title: n.Title, Kind: kind, LayerID: layerID,
		Owner: n.OwnerID, CallerPrivs: n.Privs,
	}
	if n.Owner != nil {
		o.OwnerNick = n.Owner.Nick
	}
	if n.DefaultAccess != nil {
		o.FormRules, o.FormRulesKnown = *n.DefaultAccess, true
	}
	if n.Access == nil || n.AccessDenied {
		return o
	}
	o.AccessKnown = true
	o.All = *n.Access
	for i := range *n.Access {
		if g.matches(&(*n.Access)[i]) {
			o.Rule = &(*n.Access)[i]
			break
		}
	}
	return o
}

// systemKind maps a system form title to what the access worker cascades from.
// The worker compares the title of the actor's system form with these names.
func systemKind(n *apiNode) string {
	if n.FormType != formTypeSystem {
		return ""
	}
	switch n.FormTitle {
	case "Graphs", "graphs":
		return kindGraph
	case "Layers", "layers":
		return kindLayer
	}
	return ""
}

func getJSON(ctx context.Context, apiURL string, out any) error {
	body, err := ecore.PapiGET(ctx, apiURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("parse %s: %w (body: %.200s)", apiURL, err, body)
	}
	return nil
}

func fetchActor(ctx context.Context, base, id string) (*apiNode, error) {
	var resp struct {
		Data *apiNode `json:"data"`
	}
	u := fmt.Sprintf("%s/actors/%s?filter=%s", base, ecore.Seg(id), url.QueryEscape(nodeFilter))
	if err := getJSON(ctx, u, &resp); err != nil {
		return nil, err
	}
	if resp.Data == nil || resp.Data.ID == "" {
		return nil, fmt.Errorf("actor %s not found", id)
	}
	return resp.Data, nil
}

func fetchHierarchyEdgeTypeID(ctx context.Context, base, accID string) (int, error) {
	var resp struct {
		Data []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := getJSON(ctx, fmt.Sprintf("%s/edge_types/%s", base, ecore.Seg(accID)), &resp); err != nil {
		return 0, err
	}
	for _, et := range resp.Data {
		if et.Name == "hierarchy" {
			return et.ID, nil
		}
	}
	return 0, errors.New("hierarchy edge type not found in the workspace")
}

// fetchLinked returns the actors one hierarchy edge away from the root, in
// either direction — the set the access worker picks a Graph's layers from.
func fetchLinked(ctx context.Context, base, rootID string, edgeTypeID int) ([]apiNode, error) {
	var all []apiNode
	for offset := 0; ; offset += linkedPageLimit {
		var resp struct {
			Data struct {
				List []apiNode `json:"list"`
			} `json:"data"`
		}
		u := fmt.Sprintf("%s/graph/linked/%s?edgeTypeId=%d&limit=%d&offset=%d&withStats=false&filter=%s",
			base, ecore.Seg(rootID), edgeTypeID, linkedPageLimit, offset, url.QueryEscape(nodeFilter))
		if err := getJSON(ctx, u, &resp); err != nil {
			return nil, err
		}
		// A short page is not the last one: the server drops duplicate actors
		// after applying LIMIT. Only an empty page ends the walk.
		if len(resp.Data.List) == 0 {
			return all, nil
		}
		all = append(all, resp.Data.List...)
		if len(all) > maxObjects {
			return nil, errTooLarge
		}
	}
}

// fetchNeighbourIDs returns the ids of every actor joined to the root by a
// hierarchy edge, read from the root's raw edge list. Unlike /graph/linked,
// that list is not filtered by the caller's own access rules, so it also names
// layers the caller holds no rule on — which the worker still cascades into
// when the caller is the workspace owner.
func fetchNeighbourIDs(ctx context.Context, base, rootID string, edgeTypeID int) ([]string, error) {
	var ids []string
	seen := map[string]bool{rootID: true}
	for offset := 0; ; offset += linkedPageLimit {
		var resp struct {
			Data []struct {
				Source string `json:"source"`
				Target string `json:"target"`
			} `json:"data"`
		}
		u := fmt.Sprintf("%s/graph/actor_links/%s?edgeTypeId=%d&limit=%d&offset=%d",
			base, ecore.Seg(rootID), edgeTypeID, linkedPageLimit, offset)
		if err := getJSON(ctx, u, &resp); err != nil {
			return nil, err
		}
		if len(resp.Data) == 0 {
			return ids, nil
		}
		for _, e := range resp.Data {
			for _, id := range []string{e.Source, e.Target} {
				if id != "" && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > maxObjects {
			return nil, errTooLarge
		}
	}
}

// fetchLayerNodes pages through the actors placed on a layer.
func fetchLayerNodes(ctx context.Context, base, layerID string) ([]apiNode, error) {
	var all []apiNode
	for offset := 0; ; offset += layerPageLimit {
		var resp struct {
			Data []apiNode `json:"data"`
		}
		u := fmt.Sprintf("%s/graph_layers/paginated/%s?type=nodes&limit=%d&offset=%d&filter=%s",
			base, ecore.Seg(layerID), layerPageLimit, offset, url.QueryEscape(nodeFilter))
		if err := getJSON(ctx, u, &resp); err != nil {
			return nil, err
		}
		// A short page is not the last one: the server drops deleted actors
		// after applying LIMIT. Only an empty page ends the walk.
		if len(resp.Data) == 0 {
			return all, nil
		}
		all = append(all, resp.Data...)
		if len(all) > maxObjects {
			return nil, errTooLarge
		}
	}
}

// collect reads the root, its layers and the actors placed on them.
//
// nonOwner says the caller is known not to own the workspace (see unreadable).
func collect(ctx context.Context, base, accID, rootID string, g grantee, nonOwner bool) (*snapshot, error) {
	root, err := fetchActor(ctx, base, rootID)
	if err != nil {
		return nil, fmt.Errorf("read root actor: %w", err)
	}
	kind := systemKind(root)
	if kind == "" {
		return nil, fmt.Errorf("actor %s (%q, form %q) is neither a Graphs root nor a Layers layer actor: "+
			"shareGraph shares a graph or one layer; to share a single actor use saveAccessRules with notify=false",
			rootID, root.Title, root.FormTitle)
	}

	snap := &snapshot{Root: newObject(root, kind, "", g)}
	seen := map[string]bool{root.ID: true}
	snap.Objects = append(snap.Objects, snap.Root)

	layers := []apiNode{*root}
	if kind == kindGraph {
		if accID == "" {
			accID = root.AccID
		}
		layers, err = graphLayers(ctx, base, accID, root.ID, g, snap, seen, nonOwner)
		if err != nil {
			return nil, err
		}
	}
	for i := range layers {
		if err := collectLayer(ctx, base, &layers[i], g, snap, seen, nonOwner); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

// graphLayers resolves the layers of a Graphs root and records, as gaps, the
// other actors hanging off the root that a share never reaches.
func graphLayers(ctx context.Context, base, accID, rootID string, g grantee, snap *snapshot, seen map[string]bool, nonOwner bool) ([]apiNode, error) {
	edgeTypeID, err := fetchHierarchyEdgeTypeID(ctx, base, accID)
	if err != nil {
		return nil, fmt.Errorf("resolve hierarchy edge type: %w", err)
	}
	linked, err := fetchLinked(ctx, base, rootID, edgeTypeID)
	if err != nil {
		return nil, fmt.Errorf("list the graph's layers: %w", err)
	}
	neighbourIDs, err := fetchNeighbourIDs(ctx, base, rootID, edgeTypeID)
	if err != nil {
		return nil, fmt.Errorf("list the graph root's links: %w", err)
	}
	byID := map[string]*apiNode{}
	for i := range linked {
		if linked[i].ID != "" {
			byID[linked[i].ID] = &linked[i]
		}
	}
	inEdges := map[string]bool{}
	var layers []apiNode
	for _, id := range neighbourIDs {
		inEdges[id] = true
		n := byID[id]
		if n == nil {
			// Named by the edge list but not by the access-filtered list: read
			// it directly. If that fails the graph cannot be fully described.
			n, err = fetchActor(ctx, base, id)
			if err != nil {
				snap.unreadable(gap{
					ID: id, Kind: "unreadableNeighbour",
					Reason: fmt.Sprintf("linked to the graph root but not readable (%v): it may be a layer the share cascades into", err),
				}, err, nonOwner)
				continue
			}
		}
		if seen[n.ID] {
			continue
		}
		if systemKind(n) != kindLayer {
			snap.Gaps = append(snap.Gaps, gap{
				ID: n.ID, Title: n.Title, Kind: "linkedActor",
				Reason: "linked to the graph root but not a layer: a graph share cascades only to Layers-form actors and what is placed on them",
			})
			continue
		}
		seen[n.ID] = true
		snap.Objects = append(snap.Objects, newObject(n, kindLayer, "", g))
		layers = append(layers, *n)
	}
	for id := range byID {
		if !inEdges[id] && id != rootID {
			snap.Incomplete = append(snap.Incomplete, gap{
				ID: id, Title: byID[id].Title, Kind: "listMismatch",
				Reason: "returned as linked to the root but absent from the root's edge list: the two reads disagree, so the layer set is not established",
			})
		}
	}
	sort.Slice(snap.Incomplete, func(i, j int) bool { return snap.Incomplete[i].ID < snap.Incomplete[j].ID })
	return layers, nil
}

func collectLayer(ctx context.Context, base string, layer *apiNode, g grantee, snap *snapshot, seen map[string]bool, nonOwner bool) error {
	nodes, err := fetchLayerNodes(ctx, base, layer.ID)
	if errors.Is(err, errTooLarge) {
		return err
	}
	if err != nil {
		// The layer itself still counts (it is already in Objects); what is on
		// it could not be read, which blocks the share.
		snap.Layers = append(snap.Layers, layerInfo{ID: layer.ID, Title: layer.Title})
		snap.unreadable(gap{
			ID: layer.ID, Title: layer.Title, Kind: "unreadableLayer",
			Reason: fmt.Sprintf("the actors on this layer could not be listed (%v), so they are neither counted nor verified", err),
		}, err, nonOwner)
		return nil
	}
	count := 0
	for i := range nodes {
		n := &nodes[i]
		if n.ID == "" {
			continue
		}
		count++
		if nested := systemKind(n); nested != "" && n.ID != snap.Root.ID {
			snap.Gaps = append(snap.Gaps, gap{
				ID: n.ID, Title: n.Title, Kind: "nested" + strings.ToUpper(nested[:1]) + nested[1:],
				Reason: "a " + nested + " placed as a node: the node itself receives the rule, what is inside it does not — share it with its own shareGraph call",
			})
		}
		if seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		snap.Objects = append(snap.Objects, newObject(n, kindNode, layer.ID, g))
		if len(snap.Objects) > maxObjects {
			return errTooLarge
		}
	}
	snap.Layers = append(snap.Layers, layerInfo{ID: layer.ID, Title: layer.Title, NodeCount: count})
	return nil
}

// caller is the user the request runs as, as far as it can be established.
type caller struct {
	// WorkspaceOwner is whether the caller holds the owner role of the
	// workspace, nil when that could not be read. The access worker treats the
	// owner differently: it neither skips objects nor clips privileges.
	WorkspaceOwner *bool  `json:"workspaceOwner,omitempty"`
	UserID         int    `json:"userId,omitempty"`
	Source         string `json:"source"` // "token" | "unknown"
	// Note says, in plain words, why the count is cautious when the caller is
	// not identifiable.
	Note string `json:"note,omitempty"`
	// ClaimedUserID echoes the callerUserId argument. It is shown, never used:
	// an id the model supplies cannot take actors out of the e-mail count.
	ClaimedUserID int `json:"claimedUserId,omitempty"`
}

// isOwner / nonOwner are true only when the role is known.
func (c caller) isOwner() bool  { return c.WorkspaceOwner != nil && *c.WorkspaceOwner }
func (c caller) nonOwner() bool { return c.WorkspaceOwner != nil && !*c.WorkspaceOwner }

// ownerRoleID is the workspace owner role, the one the worker checks.
const ownerRoleID = 1

// The other workspace roles, as the backend numbers them.
const (
	adminRoleID  = 2
	memberRoleID = 3
	guestRoleID  = 4
)

// workspaceOwner reads the caller's roles in the workspace from the workspace
// list, which the server fills from the same session the worker's task context
// is built from. It returns nil when the workspace is not in the list.
func workspaceOwner(ctx context.Context, base, accID string) *bool {
	var resp struct {
		Data []struct {
			ID    string `json:"id"`
			Roles []struct {
				ID optInt `json:"id"`
			} `json:"roles"`
		} `json:"data"`
	}
	if err := getJSON(ctx, base+"/workspaces?limit=200", &resp); err != nil {
		return nil
	}
	for _, ws := range resp.Data {
		if !strings.EqualFold(ws.ID, accID) {
			continue
		}
		owner := false
		for _, r := range ws.Roles {
			owner = owner || (r.ID.Valid && r.ID.N == ownerRoleID)
		}
		return &owner
	}
	return nil
}

// resolveCaller finds the workspace user id of the caller. The public API has
// no "current user" route: an OAuth token carries the account id as its `sub`
// claim, which the users route resolves to the workspace user. An API key is
// opaque, so there the caller stays unknown and every owner counts as foreign.
func resolveCaller(ctx context.Context, base, accID string, claimed int) caller {
	c := caller{Source: "unknown", ClaimedUserID: max(claimed, 0), WorkspaceOwner: workspaceOwner(ctx, base, accID)}
	saID := tokenSubject(ecore.AuthHeaderForContext(ctx))
	if saID == "" {
		return c
	}
	var resp struct {
		Data struct {
			ID optInt `json:"id"`
		} `json:"data"`
	}
	u := fmt.Sprintf("%s/users/%s/%s?type=sa", base, ecore.Seg(accID), ecore.Seg(saID))
	if err := getJSON(ctx, u, &resp); err == nil && resp.Data.ID.Valid && resp.Data.ID.N > 0 {
		c.UserID, c.Source = resp.Data.ID.N, "token"
	}
	return c
}

// Whether a user grantee manages the workspace decides what the API saves for
// them: it raises a manager's request to view+modify+remove before the worker
// runs. The backend decides that by the `workspaceManaging` permission, which
// the public API does not expose; the users route reports workspace roles
// instead. Taking the owner and admin role ids as "holds that permission" and
// member and guest as "does not" is an assumption (the default role set), and
// any other role falls back to the conservative count.
const (
	managerUnknown = iota
	managerNo
	managerYes
)

const (
	roleSourceAPI        = "workspace users API"
	roleSourceUnreadable = "not readable — counted conservatively"
	roleSourceGroup      = "not applicable to a group"
)

// roleInfo is what is known about a grantee's workspace role.
type roleInfo struct {
	Manager int
	Role    string
	Source  string
}

// granteeRole reads the grantee's workspace roles. Anything other than a clear
// answer — an unreadable user, no roles, a role id it does not know — is
// "unknown", which the forecast treats as "may be a manager".
func granteeRole(ctx context.Context, base, accID string, g grantee) roleInfo {
	if g.isGroup() {
		return roleInfo{Manager: managerNo, Role: "group", Source: roleSourceGroup}
	}
	unknown := roleInfo{Manager: managerUnknown, Role: "unknown", Source: roleSourceUnreadable}
	if g.UserID == 0 || accID == "" {
		return unknown
	}
	var resp struct {
		Data struct {
			Roles []struct {
				ID   optInt `json:"id"`
				Name string `json:"name"`
			} `json:"roles"`
		} `json:"data"`
	}
	if err := getJSON(ctx, fmt.Sprintf("%s/users/%s/%d", base, ecore.Seg(accID), g.UserID), &resp); err != nil || len(resp.Data.Roles) == 0 {
		return unknown
	}
	info := roleInfo{Manager: managerNo, Source: roleSourceAPI}
	names := make([]string, 0, len(resp.Data.Roles))
	for _, r := range resp.Data.Roles {
		names = append(names, strings.ToLower(r.Name))
		switch {
		case !r.ID.Valid:
			return unknown
		case r.ID.N == ownerRoleID || r.ID.N == adminRoleID:
			info.Manager = managerYes
		case r.ID.N != memberRoleID && r.ID.N != guestRoleID:
			return unknown // a role this code does not know
		}
	}
	info.Role = strings.Join(names, ", ")
	return info
}

// granteeLabel names the grantee for the confirmation prompt, with the nick
// when the users route gives one.
func granteeLabel(ctx context.Context, base, accID string, g grantee) string {
	if g.isGroup() {
		return fmt.Sprintf("group %d (every member of the group)", g.GroupID)
	}
	var resp struct {
		Data struct {
			Nick string `json:"nick"`
		} `json:"data"`
	}
	u := fmt.Sprintf("%s/users/%s/%d", base, ecore.Seg(accID), g.UserID)
	if err := getJSON(ctx, u, &resp); err == nil && resp.Data.Nick != "" {
		return fmt.Sprintf("%s (user %d)", resp.Data.Nick, g.UserID)
	}
	return fmt.Sprintf("user %d", g.UserID)
}

// tokenSubject returns the `sub` claim of a "Simulator <jwt>" Authorization
// value, or "" for any other credential. The signature is not checked: the
// claim only selects whose actors are counted as the caller's own, and the
// server authenticates every request by itself.
func tokenSubject(authHeader string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(authHeader), " ")
	if !ok || scheme != "Simulator" {
		return ""
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Sub json.RawMessage `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	sub := strings.Trim(string(claims.Sub), `"`)
	if _, err := strconv.Atoi(sub); err != nil || sub == "0" {
		return ""
	}
	return sub
}
