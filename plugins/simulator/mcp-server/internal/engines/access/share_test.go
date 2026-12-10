package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	rootID   = "10000000-0000-0000-0000-000000000001"
	layerA   = "20000000-0000-0000-0000-00000000000a"
	layerB   = "20000000-0000-0000-0000-00000000000b"
	callerID = 1
	granteeN = 4210
)

func nodeID(n int) string { return fmt.Sprintf("30000000-0000-0000-0000-%012d", n) }

type fakeActor struct {
	id, title, formTitle, formType string
	owner                          int    // 0 = owner not reported
	noView                         bool   // the caller holds no rule here: the cascade skips it
	callerPrivs                    *privs // nil = full (or none when noView)
	unreadable                     bool   // GET /actors/{id} answers 403
	access                         map[int]privs
	orders                         map[int]string   // raw reactionOrders JSON per user
	groups                         map[int]bool     // access ids that are group ids
	formRules                      []map[string]any // rules on all actors of the actor's form
}

// fakeBackend is a minimal pong-server: one graph root, its layers, the actors
// placed on them, and an access_rules save that cascades like the worker does.
type fakeBackend struct {
	t  *testing.T
	mu sync.Mutex

	actors       map[string]*fakeActor
	layers       []string            // hierarchy-linked to the root, visible in /graph/linked
	hidden       []string            // hierarchy-linked, but filtered out of /graph/linked
	linked       []string            // other actors linked to the root
	ghost        []string            // returned by /graph/linked but absent from the edge list
	placed       map[string][]string // layerId → actor ids
	linkedPage   int                 // actors per /graph/linked page (0 = all on the first)
	linkedDup    bool                // repeat the previous page's last actor on each page
	owner        bool                // the caller holds the workspace owner role
	granteeRoles []int               // the grantee's workspace role ids; empty = not reported
	requests     int                 // every request that reached the backend
	taskStatus   string              // "" → the tasks route rejects accessRules (400)
	applyAfter   int                 // verification passes before the cascade lands

	saves     []string // raw query of every access_rules POST
	saveBody  string
	writes    []string // every other non-GET request (must stay empty)
	passes    int
	cascading bool
}

func newBackend(t *testing.T) *fakeBackend {
	t.Helper()
	return &fakeBackend{t: t, actors: map[string]*fakeActor{}, placed: map[string][]string{}}
}

func (b *fakeBackend) add(a *fakeActor) *fakeActor {
	if a.access == nil {
		a.access = map[int]privs{}
	}
	if a.formRules == nil {
		a.formRules = []map[string]any{}
	}
	if a.formTitle == "" {
		a.formTitle, a.formType = "Actor", "custom"
	}
	b.actors[a.id] = a
	return a
}

func (b *fakeBackend) addLayer(id string) {
	b.add(&fakeActor{id: id, title: "L" + id[len(id)-1:], formTitle: "Layers", formType: "system", owner: callerID})
}

// graph builds root → layerA with n actors owned by the given owners (cycled).
func (b *fakeBackend) graph(n int, owners ...int) {
	b.add(&fakeActor{id: rootID, title: "Sales", formTitle: "Graphs", formType: "system", owner: callerID})
	b.addLayer(layerA)
	b.layers = []string{layerA}
	for i := range n {
		id := nodeID(i + 1)
		b.add(&fakeActor{id: id, title: fmt.Sprintf("N%d", i+1), owner: owners[i%len(owners)]})
		b.placed[layerA] = append(b.placed[layerA], id)
	}
}

func (b *fakeBackend) nodeJSON(a *fakeActor) map[string]any {
	rules := []map[string]any{}
	for uid, p := range a.access {
		r := map[string]any{"userId": uid, "userType": "user", "privs": map[string]bool{
			"view": p.View, "modify": p.Modify, "remove": p.Remove,
		}}
		if a.groups[uid] {
			r["userId"], r["saId"], r["userType"] = 100000+uid, uid, "group"
		}
		if raw := a.orders[uid]; raw != "" {
			r["reactionOrders"] = json.RawMessage(raw)
		}
		rules = append(rules, r)
	}
	cp := privs{View: !a.noView, Modify: !a.noView, Remove: !a.noView}
	if a.callerPrivs != nil {
		cp = *a.callerPrivs
	}
	m := map[string]any{
		"id": a.id, "accId": "ws", "title": a.title, "formTitle": a.formTitle, "formType": a.formType,
		"access": rules, "privs": cp, "defaultAccess": a.formRules,
	}
	if a.owner != 0 {
		m["ownerId"] = a.owner
		m["owner"] = map[string]any{"id": a.owner, "nick": fmt.Sprintf("nick%d", a.owner)}
	}
	return m
}

func (b *fakeBackend) cascade() {
	grant := func(id string) bool {
		a := b.actors[id]
		if a == nil || a.noView {
			return false
		}
		// Like the worker: the grant is clipped to the sharer's privileges.
		clip := fullPrivs
		if a.callerPrivs != nil {
			clip = *a.callerPrivs
		}
		a.access[granteeN] = privs{View: true, Modify: true}.and(clip)
		return true
	}
	grant(rootID)
	for _, l := range append(append([]string{}, b.layers...), b.hidden...) {
		if !grant(l) {
			continue // a skipped layer stops the cascade below it
		}
		for _, id := range b.placed[l] {
			grant(id)
		}
	}
}

func (b *fakeBackend) linkedPageOf(offset int) []map[string]any {
	all := append(append(append([]string{}, b.layers...), b.linked...), b.ghost...)
	size := b.linkedPage
	if size == 0 {
		size = len(all)
	}
	list := []map[string]any{}
	if b.linkedDup && offset > 0 && offset <= len(all) {
		list = append(list, b.nodeJSON(b.actors[all[offset-1]]))
	}
	// The client pages by its own limit; this server hands out `size` actors
	// per call regardless, so every page but the last is "short".
	page := offset / linkedPageLimit
	for i := page * size; i < len(all) && i < (page+1)*size; i++ {
		list = append(list, b.nodeJSON(b.actors[all[i]]))
	}
	return list
}

func (b *fakeBackend) handler(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests++
	send := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	path := r.URL.Path
	var offset int
	_, _ = fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset)
	if r.Method != http.MethodGet {
		if r.Method == http.MethodPost && path == "/access_rules/actor/"+rootID {
			body, _ := io.ReadAll(r.Body)
			b.saves = append(b.saves, r.URL.RawQuery)
			b.saveBody = string(body)
			b.cascading = true
			_, _ = w.Write([]byte(`{"data":[],"taskId":7}`))
			return
		}
		b.writes = append(b.writes, r.Method+" "+path)
		http.Error(w, "unexpected write", http.StatusTeapot)
		return
	}
	switch {
	case path == "/workspaces":
		role := 3 // member
		if b.owner {
			role = 1
		}
		send([]map[string]any{{"id": "other", "roles": []map[string]any{{"id": 1}}}, {"id": "ws", "roles": []map[string]any{{"id": role}}}})
	case path == "/users/ws/77":
		send(map[string]any{"id": callerID})
	case path == fmt.Sprintf("/users/ws/%d", granteeN):
		u := map[string]any{"id": granteeN, "nick": "Olena"}
		if len(b.granteeRoles) > 0 {
			roles := []map[string]any{}
			for _, id := range b.granteeRoles {
				roles = append(roles, map[string]any{"id": id, "name": map[int]string{1: "Owner", 2: "Admin", 3: "Member", 4: "Guest"}[id]})
			}
			u["roles"] = roles
		}
		send(u)
	case path == "/edge_types/ws":
		send([]map[string]any{{"id": 5, "name": "hierarchy"}})
	case path == "/tasks/ws/accessRules/7":
		if b.taskStatus == "" {
			http.Error(w, `{"message":"params/name must be equal to one of the allowed values"}`, http.StatusBadRequest)
			return
		}
		send(map[string]any{"id": 7, "status": b.taskStatus})
	case strings.HasPrefix(path, "/actors/"):
		a := b.actors[strings.TrimPrefix(path, "/actors/")]
		if a == nil {
			http.NotFound(w, r)
			return
		}
		if a.unreadable {
			http.Error(w, "Access Denied", http.StatusForbidden)
			return
		}
		if a.id == rootID && b.cascading { // one verification pass starts with the root read
			b.passes++
			if b.passes > b.applyAfter && b.taskStatus != "failed" {
				b.cascade()
			}
		}
		send(b.nodeJSON(a))
	case path == "/graph/linked/"+rootID:
		send(map[string]any{"list": b.linkedPageOf(offset)})
	case path == "/graph/actor_links/"+rootID:
		edges := []map[string]any{}
		if offset == 0 {
			for _, id := range append(append(append([]string{}, b.layers...), b.hidden...), b.linked...) {
				edges = append(edges, map[string]any{"source": rootID, "target": id, "edgeTypeId": 5})
			}
		}
		send(edges)
	case strings.HasPrefix(path, "/graph_layers/paginated/"):
		layer := b.actors[strings.TrimPrefix(path, "/graph_layers/paginated/")]
		if layer == nil || layer.noView {
			http.Error(w, "Access Denied", http.StatusForbidden)
			return
		}
		ids := b.placed[layer.id]
		page := []map[string]any{}
		for i := offset; i < len(ids) && i < offset+layerPageLimit; i++ {
			page = append(page, b.nodeJSON(b.actors[ids[i]]))
		}
		send(page)
	default:
		b.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// noWrite fails the test when any write reached the backend.
func (b *fakeBackend) noWrite(t *testing.T) {
	t.Helper()
	if len(b.saves) != 0 || len(b.writes) != 0 {
		t.Fatalf("no write may reach the backend, got saves=%v writes=%v", b.saves, b.writes)
	}
}

// human is the person at the client: it records what it was asked.
type human struct {
	supported bool // the client can show a confirmation prompt
	accept    bool
	prompts   []string
	during    func() // what happens in the world while the prompt is open
}

func (h *human) ask(_ context.Context, message string) (accepted, asked bool) {
	if !h.supported {
		return false, false
	}
	h.prompts = append(h.prompts, message)
	if h.during != nil {
		h.during()
	}
	return h.accept, true
}

// jwtFor builds an unsigned token whose `sub` is the caller's account id.
func jwtFor(sub string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return "Simulator " + enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"sub":"`+sub+`"}`)) + ".sig"
}

var oauth = jwtFor("77")

// session is one client connection to the tool over a fake backend.
type session struct {
	t    *testing.T
	b    *fakeBackend
	h    *human
	ctx  context.Context
	auth string
}

// connect opens a session on a server whose operator allows confirmed
// e-mailing shares (SIMULATOR_SHARE_EMAILS=ask); connectPolicy picks the
// setting, "" being the unset default.
func connect(t *testing.T, b *fakeBackend, auth string, h *human) *session {
	t.Helper()
	return connectPolicy(t, b, auth, h, policyAsk)
}

func connectPolicy(t *testing.T, b *fakeBackend, auth string, h *human, policy string) *session {
	t.Helper()
	t.Setenv(EnvShareEmails, policy)
	srv := httptest.NewServer(http.HandlerFunc(b.handler))
	t.Cleanup(srv.Close)
	prevStateless, prevPoll := ecore.IsStateless(), pollInterval
	ecore.SetStateless(true)
	pollInterval = time.Millisecond
	t.Cleanup(func() { ecore.SetStateless(prevStateless); pollInterval = prevPoll })
	if h == nil {
		h = &human{}
	}
	ctx := apiclient.WithWorkspaceID(apiclient.WithAuthorization(apiclient.WithBaseURL(context.Background(), srv.URL), auth), "ws")
	return &session{t: t, b: b, h: h, ctx: ctx, auth: auth}
}

// call runs the tool once and returns the parsed result, the raw text and
// whether the tool reported an error.
func (s *session) call(args map[string]any) (*result, string, bool) {
	s.t.Helper()
	full := map[string]any{"rootId": rootID, "userId": granteeN, "privs": map[string]any{"view": true, "modify": true, "remove": false}}
	for k, v := range args {
		if v == nil {
			delete(full, k)
		} else {
			full[k] = v
		}
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = full
	out, err := handleShareGraph(s.ctx, req, s.h.ask)
	if err != nil {
		s.t.Fatalf("handler error: %v", err)
	}
	text := out.Content[0].(mcp.TextContent).Text
	var res result
	if i := strings.Index(text, "{"); i >= 0 {
		_ = json.Unmarshal([]byte(text[i:]), &res)
	}
	if len(s.b.writes) > 0 {
		s.t.Errorf("unexpected writes: %v", s.b.writes)
	}
	return &res, text, out.IsError
}

// share does what a client does: a dry run, then confirm with its token.
func (s *session) share(args map[string]any) (*result, string, bool) {
	s.t.Helper()
	dry, text, isErr := s.call(args)
	if isErr {
		s.t.Fatalf("dry run failed: %s", text)
	}
	confirm := map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken}
	for k, v := range args {
		confirm[k] = v
	}
	return s.call(confirm)
}

func TestDryRunCountsOwnerEmailsAndWritesNothing(t *testing.T) {
	b := newBackend(t)
	b.graph(5, callerID, 900, 900, 901, 0)           // 1 own, 2 of 900, 1 of 901, 1 owner unknown
	b.actors[nodeID(2)].access[granteeN] = fullPrivs // already shared in full: no change, no e-mail
	// A layer placed as a node, and a non-layer actor linked to the root.
	b.addLayer(layerB)
	b.placed[layerA] = append(b.placed[layerA], layerB)
	b.add(&fakeActor{id: nodeID(50), title: "Child", owner: callerID})
	b.linked = []string{nodeID(50)}

	h := &human{supported: true, accept: true}
	res, text, isErr := connect(t, b, oauth, h).call(map[string]any{"privs": map[string]any{"view": true, "modify": true, "remove": true}})
	if isErr {
		t.Fatalf("dry run failed: %s", text)
	}
	b.noWrite(t)
	if len(h.prompts) != 0 {
		t.Errorf("a dry run must not ask the user, asked: %v", h.prompts)
	}
	if res.Caller.WorkspaceOwner == nil || *res.Caller.WorkspaceOwner {
		t.Errorf("the caller is a plain member, got workspaceOwner=%v", res.Caller.WorkspaceOwner)
	}
	if res.Mode != "dryRun" || res.Root.Kind != kindGraph || res.Caller.Source != "token" || res.Caller.UserID != callerID {
		t.Errorf("mode/root/caller = %q/%q/%+v", res.Mode, res.Root.Kind, res.Caller)
	}
	if res.NodeCount != 6 || res.ObjectCount != 8 || len(res.Layers) != 1 || res.Layers[0].NodeCount != 6 {
		t.Errorf("counts: nodes=%d objects=%d layers=%+v", res.NodeCount, res.ObjectCount, res.Layers)
	}
	if res.AlreadyShared != 1 || res.WouldChange != 7 {
		t.Errorf("alreadyShared=%d wouldChange=%d, want 1 and 7", res.AlreadyShared, res.WouldChange)
	}
	est := res.ExpectedOwnerEmail
	// 900 owns nodes 2 and 3, node 2 is unchanged → 1; 901 → 1; unknown owner → 1.
	if est.Total != 3 || est.MaxPerOwner != 1 || len(est.ByOwner) != 3 {
		t.Errorf("e-mail estimate = %+v", est)
	}
	if res.WouldRefuse || !res.NeedsHumanConfirmation || res.ConfirmToken == "" {
		t.Errorf("refuse=%t needsHuman=%t token=%q", res.WouldRefuse, res.NeedsHumanConfirmation, res.ConfirmToken)
	}
	kinds := map[string]string{}
	for _, g := range res.NotReached {
		kinds[g.ID] = g.Kind
	}
	if kinds[layerB] != "nestedLayer" || kinds[nodeID(50)] != "linkedActor" {
		t.Errorf("notReached = %+v", res.NotReached)
	}
}

func TestZeroEmailsSharesWithoutAskingTheUser(t *testing.T) {
	b := newBackend(t)
	b.graph(220, callerID) // five pages of placed actors, all the caller's own
	b.applyAfter = 1       // the cascade lands after the first verification pass
	h := &human{supported: true}
	res, text, isErr := connect(t, b, oauth, h).share(nil)
	if isErr {
		t.Fatalf("share failed: %s", text)
	}
	if len(h.prompts) != 0 {
		t.Errorf("nobody is e-mailed, so the user must not be asked: %v", h.prompts)
	}
	if len(b.saves) != 1 || b.saves[0] != "notify=false" {
		t.Fatalf("want exactly one root save with notify=false, got %v", b.saves)
	}
	var body []struct {
		Action string `json:"action"`
		Data   struct {
			UserID int             `json:"userId"`
			Privs  map[string]bool `json:"privs"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(b.saveBody), &body); err != nil || len(body) != 1 {
		t.Fatalf("save body = %s (%v)", b.saveBody, err)
	}
	if body[0].Action != "create" || body[0].Data.UserID != granteeN || !body[0].Data.Privs["modify"] || body[0].Data.Privs["remove"] {
		t.Errorf("save body = %s", b.saveBody)
	}
	if res.Mode != "applied" || res.TaskID != "7" || res.TimedOut || res.HumanConfirmation != "" {
		t.Errorf("mode=%q task=%q timedOut=%t human=%q", res.Mode, res.TaskID, res.TimedOut, res.HumanConfirmation)
	}
	if res.CoveredCount == nil || *res.CoveredCount != 222 || len(res.NotCovered) != 0 || len(res.Partial) != 0 {
		t.Errorf("covered=%v notCovered=%d partial=%d", res.CoveredCount, len(res.NotCovered), len(res.Partial))
	}
	if len(res.Covered) != listCap || len(res.Truncated) != 1 {
		t.Errorf("covered list should be capped at %d with a truncation note, got %d / %v", listCap, len(res.Covered), res.Truncated)
	}

	// A second share of the caller's own graph still e-mails nobody.
	again, _, _ := connect(t, b, oauth, h).call(nil)
	if again.ExpectedOwnerEmail.Total != 0 || again.NeedsHumanConfirmation {
		t.Errorf("re-run: estimate=%+v", again.ExpectedOwnerEmail)
	}
}

func TestOwnerEmailsAskTheUserAndAcceptWritesOnce(t *testing.T) {
	b := newBackend(t)
	b.graph(4, 900, 900, 900, callerID)
	h := &human{supported: true, accept: true}
	res, text, isErr := connect(t, b, oauth, h).share(nil)
	if isErr || res.Mode != "applied" || res.HumanConfirmation != "accepted" {
		t.Fatalf("an accepted share should apply: err=%t text=%s", isErr, text)
	}
	if len(b.saves) != 1 {
		t.Fatalf("want exactly one write, got %v", b.saves)
	}
	if len(h.prompts) != 1 {
		t.Fatalf("the user must be asked exactly once, got %d prompts", len(h.prompts))
	}
	want := "Share graph \"Sales\" with Olena (user 4210) (view + modify)?\n\n" +
		"This will send 3 \"Access changed\" e-mail(s) to the owners of actors in it. " +
		"These e-mails cannot be switched off for this share:\n" +
		"- nick900 (user 900): 3 e-mails\n\n" +
		"6 object(s) in total will be shared (id " + rootID + "). Tick the box and accept to send the e-mails and share; " +
		"decline or cancel and nothing is changed."
	if h.prompts[0] != want {
		t.Errorf("prompt =\n%s\nwant\n%s", h.prompts[0], want)
	}
}

func TestDeclinedConfirmationWritesNothing(t *testing.T) {
	b := newBackend(t)
	b.graph(2, 900)
	h := &human{supported: true, accept: false}
	_, text, isErr := connect(t, b, oauth, h).share(nil)
	if !isErr || !strings.Contains(text, "did not accept") {
		t.Fatalf("a declined share must be refused, got: %s", text)
	}
	if len(h.prompts) != 1 {
		t.Errorf("prompts = %d, want 1", len(h.prompts))
	}
	b.noWrite(t)
}

func TestNoElicitationRefusesAnyOwnerEmailAndNoArgumentBypassesIt(t *testing.T) {
	b := newBackend(t)
	b.graph(6, 900, 901, 902, 903, 904, 905) // six owners, one e-mail each
	s := connect(t, b, oauth, &human{supported: false})
	dry, _, _ := s.call(nil)
	if dry.ExpectedOwnerEmail.Total != 6 || dry.ExpectedOwnerEmail.MaxPerOwner != 1 || !dry.NeedsHumanConfirmation {
		t.Fatalf("estimate = %+v", dry.ExpectedOwnerEmail)
	}
	for name, extra := range map[string]map[string]any{
		"plain":            {},
		"maxOwnerEmails":   {"maxOwnerEmails": 1000},
		"maxTotal":         {"maxEmailsTotal": 1000, "force": true},
		"claims an owner":  {"callerUserId": 900},
		"human pretended":  {"humanConfirmation": "accepted", "sendEmailsAndShare": true},
		"single e-mail ok": {"allowGroup": true},
	} {
		args := map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken}
		for k, v := range extra {
			args[k] = v
		}
		_, text, isErr := s.call(args)
		if !isErr || !strings.HasPrefix(text, "[Refused]") || !strings.Contains(text, "cannot ask the user to confirm") ||
			!strings.Contains(text, "Simulator web UI") {
			t.Errorf("%s: expected the no-prompt refusal, got: %s", name, text)
		}
		b.noWrite(t)
	}

	// One e-mail is enough to need the person.
	b1 := newBackend(t)
	b1.graph(1, 900)
	_, text, isErr := connect(t, b1, oauth, &human{supported: false}).share(nil)
	if !isErr || !strings.Contains(text, "cannot ask the user to confirm") {
		t.Errorf("a single owner e-mail must be refused without a prompt, got: %s", text)
	}
	b1.noWrite(t)
}

func TestCallerUserIDArgumentNeverReducesTheCount(t *testing.T) {
	b := newBackend(t)
	b.graph(3, 900)
	// An API key: the caller is not identifiable, every owner is foreign.
	s := connect(t, b, "Bearer key", &human{supported: false})
	plain, _, _ := s.call(nil)
	// root + layer are owned by user 1, the nodes by 900: all five are counted.
	if plain.Caller.Source != "unknown" || plain.ExpectedOwnerEmail.Total != 5 {
		t.Fatalf("caller=%+v estimate=%+v", plain.Caller, plain.ExpectedOwnerEmail)
	}
	if !strings.Contains(plain.Caller.Note, "API key") || !strings.Contains(plain.ExpectedOwnerEmail.Note, "API key") {
		t.Errorf("the dry run must say why everything is counted: caller=%+v", plain.Caller)
	}
	for _, claimed := range []int{900, callerID} {
		res, _, _ := s.call(map[string]any{"callerUserId": claimed})
		if res.Caller.Source != "unknown" || res.Caller.UserID != 0 || res.Caller.ClaimedUserID != claimed {
			t.Errorf("claimed %d: caller = %+v", claimed, res.Caller)
		}
		if res.ExpectedOwnerEmail.Total != 5 {
			t.Errorf("claimed %d: total = %d, want 5 (the argument must not subtract)", claimed, res.ExpectedOwnerEmail.Total)
		}
	}
	// With OAuth the token decides, not the argument.
	res, _, _ := connect(t, b, oauth, nil).call(map[string]any{"callerUserId": 900})
	if res.Caller.UserID != callerID || res.ExpectedOwnerEmail.Total != 3 {
		t.Errorf("token caller: %+v estimate=%+v", res.Caller, res.ExpectedOwnerEmail)
	}
	b.noWrite(t)
}

func TestOwnerWhoIsTheGranteeStillCountsAsAnEmail(t *testing.T) {
	b := newBackend(t)
	b.graph(2, granteeN) // the grantee owns the actors; the caller does not
	res, _, _ := connect(t, b, oauth, nil).call(nil)
	if res.ExpectedOwnerEmail.Total != 2 || res.ExpectedOwnerEmail.ByOwner[0].OwnerID != granteeN {
		t.Errorf("estimate = %+v", res.ExpectedOwnerEmail)
	}
}

func TestConfirmNeedsAMatchingFreshToken(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	s := connect(t, b, oauth, nil)

	// No token.
	res, text, isErr := s.call(map[string]any{"confirm": true})
	if !isErr || !strings.Contains(text, "needs the confirmToken of a dry run") || res.ConfirmToken == "" || res.Mode != "dryRun" {
		t.Fatalf("confirm without a token must return a fresh dry run, got: %s", text)
	}
	b.noWrite(t)

	// A forged token.
	_, text, isErr = s.call(map[string]any{"confirm": true, "confirmToken": "9999999999.deadbeef"})
	if !isErr || !strings.Contains(text, "does not match this share") {
		t.Fatalf("forged token: %s", text)
	}
	b.noWrite(t)

	// A token for other privileges.
	other, _, _ := s.call(map[string]any{"privs": map[string]any{"view": true}})
	_, text, isErr = s.call(map[string]any{"confirm": true, "confirmToken": other.ConfirmToken})
	if !isErr || !strings.Contains(text, "does not match this share") {
		t.Fatalf("token of another share: %s", text)
	}
	b.noWrite(t)

	// The graph changed after the dry run: one more actor, owned by someone else.
	dry, _, _ := s.call(nil)
	b.add(&fakeActor{id: nodeID(99), title: "Late", owner: 900})
	b.placed[layerA] = append(b.placed[layerA], nodeID(99))
	res, text, isErr = s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	if !isErr || !strings.Contains(text, "does not match this share") || res.ExpectedOwnerEmail.Total != 1 {
		t.Fatalf("stale token must be refused with the new forecast, got: %s", text)
	}
	b.noWrite(t)

	// An expired token.
	b2 := newBackend(t)
	b2.graph(2, callerID)
	s2 := connect(t, b2, oauth, nil)
	dry, _, _ = s2.call(nil)
	prev := timeNow
	timeNow = func() time.Time { return prev().Add(tokenTTL + time.Minute) }
	t.Cleanup(func() { timeNow = prev })
	_, text, isErr = s2.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	timeNow = prev
	if !isErr || !strings.Contains(text, "has expired") {
		t.Fatalf("expired token: %s", text)
	}
	b2.noWrite(t)
}

func TestClippedShareThatWouldReduceAccessIsRefused(t *testing.T) {
	b := newBackend(t)
	b.graph(3, 900)
	// The grantee already has view+modify on node 1; the caller only has view
	// there, so the worker would rewrite the rule down to view.
	n1 := b.actors[nodeID(1)]
	n1.access[granteeN] = privs{View: true, Modify: true}
	n1.callerPrivs = &privs{View: true}
	h := &human{supported: true, accept: true}
	s := connect(t, b, oauth, h)
	dry, _, _ := s.call(nil)
	if len(dry.PredictedDowngrades) != 1 || dry.PredictedDowngrades[0].ID != nodeID(1) || !dry.WouldRefuse {
		t.Fatalf("downgrades=%+v refuse=%t", dry.PredictedDowngrades, dry.WouldRefuse)
	}
	// The rule equals the request, yet it is rewritten: it must count as a change.
	if dry.AlreadyShared != 0 || dry.ExpectedOwnerEmail.Total != 3 {
		t.Errorf("alreadyShared=%d total=%d, want 0 and 3", dry.AlreadyShared, dry.ExpectedOwnerEmail.Total)
	}
	if dry.ConfirmToken != "" {
		t.Error("a share that would be refused must not get a confirm token")
	}
	_, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": "x"})
	if !isErr || !strings.Contains(text, "would REDUCE the grantee's existing access") {
		t.Fatalf("expected a downgrade refusal, got: %s", text)
	}
	if len(h.prompts) != 0 {
		t.Error("a refused share must not reach the user prompt")
	}
	b.noWrite(t)

	// Asking for less than the grantee holds is a reduction as well.
	_, text, isErr = s.call(map[string]any{"confirm": true, "privs": map[string]any{"view": true}})
	if !isErr || !strings.Contains(text, "would REDUCE") {
		t.Fatalf("a narrower request must be refused, got: %s", text)
	}
	b.noWrite(t)
}

func TestRuleTheWorkerWouldNormaliseCountsAsAChange(t *testing.T) {
	b := newBackend(t)
	b.graph(2, 900)
	for i := 1; i <= 2; i++ {
		b.actors[nodeID(i)].access[granteeN] = fullPrivs
	}
	b.actors[nodeID(1)].orders = map[int]string{granteeN: `{}`}         // rewritten to NULL by the worker
	b.actors[nodeID(2)].orders = map[int]string{granteeN: `{"sign":1}`} // kept as is
	res, _, _ := connect(t, b, oauth, nil).call(map[string]any{"privs": map[string]any{"view": true, "modify": true, "remove": true}})
	if res.ExpectedOwnerEmail.Total != 1 || res.AlreadyShared != 1 {
		t.Errorf("total=%d alreadyShared=%d, want 1 and 1", res.ExpectedOwnerEmail.Total, res.AlreadyShared)
	}
}

func TestLayersAreFoundAcrossShortAndOverlappingPages(t *testing.T) {
	b := newBackend(t)
	b.graph(1, callerID)
	for i, id := range []string{layerB, "20000000-0000-0000-0000-00000000000c", "20000000-0000-0000-0000-00000000000d"} {
		b.addLayer(id)
		b.layers = append(b.layers, id)
		n := nodeID(10 + i)
		b.add(&fakeActor{id: n, title: "X", owner: 900 + i})
		b.placed[id] = []string{n}
	}
	b.linkedPage = 1 // every page is far shorter than the requested limit
	b.linkedDup = true
	res, text, isErr := connect(t, b, oauth, nil).call(nil)
	if isErr || len(res.Layers) != 4 || res.ObjectCount != 9 || res.ExpectedOwnerEmail.Total != 3 {
		t.Fatalf("layers=%d objects=%d estimate=%+v text=%s", len(res.Layers), res.ObjectCount, res.ExpectedOwnerEmail, text)
	}
	if len(res.Incomplete) != 0 {
		t.Errorf("incomplete = %+v", res.Incomplete)
	}
}

func TestLayerHiddenFromTheFilteredListIsStillCounted(t *testing.T) {
	// A workspace owner holds no explicit rule on layer B, so /graph/linked
	// leaves it out — but the worker cascades into it all the same.
	b := newBackend(t)
	b.graph(1, callerID)
	b.addLayer(layerB)
	b.hidden = []string{layerB}
	for i := range 3 {
		n := nodeID(20 + i)
		b.add(&fakeActor{id: n, title: "H", owner: 900})
		b.placed[layerB] = append(b.placed[layerB], n)
	}
	res, text, isErr := connect(t, b, oauth, nil).call(nil)
	if isErr || len(res.Layers) != 2 || res.ExpectedOwnerEmail.Total != 3 || len(res.Incomplete) != 0 {
		t.Fatalf("layers=%d estimate=%+v incomplete=%+v text=%s", len(res.Layers), res.ExpectedOwnerEmail, res.Incomplete, text)
	}
}

func TestUnreadablePartOfTheGraphBlocksTheShare(t *testing.T) {
	for name, breakIt := range map[string]func(b *fakeBackend){
		"neighbour that cannot be read": func(b *fakeBackend) {
			b.addLayer(layerB)
			b.actors[layerB].unreadable = true
			b.hidden = []string{layerB}
		},
		"layer whose actors cannot be listed": func(b *fakeBackend) {
			b.addLayer(layerB)
			b.actors[layerB].noView = true
			b.layers = append(b.layers, layerB)
		},
		"edge list and linked list disagree": func(b *fakeBackend) {
			b.addLayer(layerB)
			b.ghost = []string{layerB}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBackend(t)
			b.graph(2, callerID)
			b.owner = true // the worker never skips for the workspace owner
			breakIt(b)
			h := &human{supported: true, accept: true}
			s := connect(t, b, oauth, h)
			dry, text, isErr := s.call(nil)
			if isErr || len(dry.Incomplete) != 1 || dry.Incomplete[0].ID != layerB || !dry.WouldRefuse || dry.ConfirmToken != "" {
				t.Fatalf("dry run: err=%t incomplete=%+v refuse=%t token=%q text=%s", isErr, dry.Incomplete, dry.WouldRefuse, dry.ConfirmToken, text)
			}
			_, text, isErr = s.call(map[string]any{"confirm": true, "confirmToken": "x"})
			if !isErr || !strings.Contains(text, "could not be read") {
				t.Fatalf("expected an incomplete-graph refusal, got: %s", text)
			}
			if len(h.prompts) != 0 {
				t.Error("an incomplete graph must not reach the user prompt")
			}
			b.noWrite(t)
		})
	}
}

func TestActorOnTwoLayersIsCountedOnce(t *testing.T) {
	b := newBackend(t)
	b.graph(2, 900)
	b.addLayer(layerB)
	b.layers = append(b.layers, layerB)
	b.placed[layerB] = []string{nodeID(1), nodeID(2)} // the same two actors again
	res, _, _ := connect(t, b, oauth, nil).call(nil)
	if res.NodeCount != 2 || res.ObjectCount != 5 || res.ExpectedOwnerEmail.Total != 2 {
		t.Errorf("nodes=%d objects=%d total=%d, want 2, 5, 2", res.NodeCount, res.ObjectCount, res.ExpectedOwnerEmail.Total)
	}
}

func TestMoreThanOnePageOfNodesIsCounted(t *testing.T) {
	b := newBackend(t)
	b.graph(120, 900)
	res, _, _ := connect(t, b, oauth, nil).call(nil)
	if res.NodeCount != 120 || res.ExpectedOwnerEmail.Total != 120 || res.ExpectedOwnerEmail.MaxPerOwner != 120 {
		t.Errorf("nodes=%d estimate=%+v", res.NodeCount, res.ExpectedOwnerEmail)
	}
}

func TestGroupRefusedWithoutAllowGroup(t *testing.T) {
	b := newBackend(t)
	b.graph(1, callerID)
	s := connect(t, b, oauth, nil)
	group := map[string]any{"userId": nil, "groupId": 88}
	dry, _, isErr := s.call(group)
	if isErr || !dry.WouldRefuse || !strings.Contains(dry.RefusalReason, "allowGroup=true") || dry.ConfirmToken != "" ||
		dry.Grantee["groupId"] != float64(88) {
		t.Errorf("group dry run: err=%t result=%+v", isErr, dry)
	}
	_, text, isErr := s.call(map[string]any{"userId": nil, "groupId": 88, "confirm": true, "confirmToken": "x"})
	if !isErr || !strings.HasPrefix(text, "[Refused]") || !strings.Contains(text, "allowGroup=true") {
		t.Fatalf("expected a group refusal, got: %s", text)
	}
	b.noWrite(t)
}

func TestSilentSkipIsReported(t *testing.T) {
	b := newBackend(t)
	b.graph(3, callerID)
	b.actors[nodeID(2)].noView = true // the caller holds no rule here: the worker skips it without an error
	s := connect(t, b, oauth, nil)
	dry, _, _ := s.call(nil)
	if len(dry.PredictedSkipped) != 1 || dry.PredictedSkipped[0].ID != nodeID(2) {
		t.Errorf("predictedSkipped = %+v", dry.PredictedSkipped)
	}
	res, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	if isErr {
		t.Fatalf("share failed: %s", text)
	}
	if len(b.saves) != 1 {
		t.Fatalf("saves = %v", b.saves)
	}
	if len(res.NotCovered) != 1 || res.NotCovered[0].ID != nodeID(2) || *res.CoveredCount != 4 {
		t.Fatalf("the skipped node must be the only notCovered entry, got %+v (covered %v)", res.NotCovered, res.CoveredCount)
	}
	if res.TimedOut {
		t.Error("a settled share with a skipped node must not wait for the timeout")
	}
}

func TestWaitEndsWithTimedOutWhenTheCascadeIsSlow(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.applyAfter = 1 << 30 // the cascade never lands within the wait
	s := connect(t, b, oauth, nil)
	dry, _, _ := s.call(nil)
	start := time.Now()
	// The clock runs fast, so the 20 s default wait elapses after a few passes.
	prev := timeNow
	timeNow = func() time.Time { return start.Add(time.Since(start) * 10000) }
	t.Cleanup(func() { timeNow = prev })
	res, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	if isErr || !res.TimedOut || !strings.Contains(res.Next, "Do NOT send it again") {
		t.Fatalf("err=%t timedOut=%t next=%q text=%s", isErr, res.TimedOut, res.Next, text)
	}
	if len(b.saves) != 1 {
		t.Errorf("saves = %v", b.saves)
	}
}

func TestTaskFailureIsAnError(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.taskStatus = "failed"
	res, text, isErr := connect(t, b, oauth, nil).share(nil)
	if !isErr || !strings.Contains(text, "access task 7 failed") {
		t.Fatalf("a failed task must be an error, got: %s", text)
	}
	if len(b.saves) != 1 {
		t.Errorf("the save must not be retried after a failure: %v", b.saves)
	}
	if res.TaskStatus != "failed" || len(res.NotCovered) != 4 {
		t.Errorf("status=%q notCovered=%d", res.TaskStatus, len(res.NotCovered))
	}
}

func TestCompletedTaskStatusEndsTheWait(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.taskStatus = "completed"
	res, text, isErr := connect(t, b, oauth, nil).share(nil)
	if isErr || res.TaskStatus != "completed" || len(res.NotCovered) != 0 {
		t.Fatalf("err=%t status=%q notCovered=%d text=%s", isErr, res.TaskStatus, len(res.NotCovered), text)
	}
}

func TestArgumentValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"not a graph":    {map[string]any{"rootId": nodeID(1)}, "neither a Graphs root nor a Layers layer"},
		"bad uuid":       {map[string]any{"rootId": "../x"}, "rootId must be the UUID"},
		"no grantee":     {map[string]any{"userId": nil}, "userId is required"},
		"both grantees":  {map[string]any{"groupId": 2}, "exactly one"},
		"sign":           {map[string]any{"privs": map[string]any{"view": true, "sign": true}}, "never grants sign/ds/execute"},
		"grants nothing": {map[string]any{"privs": map[string]any{"view": false}}, "only grants access"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBackend(t)
			b.graph(1, callerID)
			tc.args["confirm"] = true
			_, text, isErr := connect(t, b, oauth, nil).call(tc.args)
			if !isErr || !strings.Contains(text, tc.want) {
				t.Errorf("want an error containing %q, got: %s", tc.want, text)
			}
			b.noWrite(t)
		})
	}
}

func TestLayerRootSharesOnlyThatLayer(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	res, text, isErr := connect(t, b, oauth, nil).call(map[string]any{"rootId": layerA})
	if isErr || res.Root.Kind != kindLayer || res.ObjectCount != 3 || res.NodeCount != 2 {
		t.Fatalf("err=%t root=%+v objects=%d nodes=%d text=%s", isErr, res.Root, res.ObjectCount, res.NodeCount, text)
	}
}

func TestTokenSubject(t *testing.T) {
	if got := tokenSubject(jwtFor("77")); got != "77" {
		t.Errorf("tokenSubject = %q, want 77", got)
	}
	for _, h := range []string{"", "Bearer abc", "Simulator not-a-jwt", jwtFor("0"), jwtFor("x")} {
		if got := tokenSubject(h); got != "" {
			t.Errorf("tokenSubject(%q) = %q, want empty", h, got)
		}
	}
}

func TestNoAccessNeighbourIsAPredictedSkipForANonOwner(t *testing.T) {
	// The caller is a plain member and holds nothing on layer B. The worker
	// passes over that layer, so the share goes ahead and reports it.
	b := newBackend(t)
	b.graph(2, callerID)
	b.addLayer(layerB)
	b.actors[layerB].unreadable = true
	b.hidden = []string{layerB}
	s := connect(t, b, oauth, nil)
	dry, text, isErr := s.call(nil)
	if isErr || dry.WouldRefuse || len(dry.Incomplete) != 0 {
		t.Fatalf("a non-owner must not be refused for a layer the worker skips: refuse=%t incomplete=%+v text=%s", dry.WouldRefuse, dry.Incomplete, text)
	}
	if len(dry.PredictedSkipped) != 1 || dry.PredictedSkipped[0].ID != layerB {
		t.Errorf("predictedSkipped = %+v", dry.PredictedSkipped)
	}
	res, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	if isErr || res.Mode != "applied" || len(b.saves) != 1 {
		t.Fatalf("the share should apply: err=%t saves=%v text=%s", isErr, b.saves, text)
	}
}

func TestWorkspaceOwnerIsNotClipped(t *testing.T) {
	// The owner's reported privileges on a node are narrow, but the worker does
	// not clip the owner: a group's rule that equals the request stays as it is.
	const group = 88
	setup := func(owner bool) *result {
		b := newBackend(t)
		b.graph(2, 900)
		b.owner = owner
		n1 := b.actors[nodeID(1)]
		n1.callerPrivs = &privs{View: true}
		n1.access[group] = privs{View: true, Modify: true}
		n1.groups = map[int]bool{group: true}
		res, _, _ := connect(t, b, oauth, nil).call(map[string]any{"userId": nil, "groupId": group, "allowGroup": true})
		return res
	}
	asOwner := setup(true)
	if len(asOwner.PredictedDowngrades) != 0 || asOwner.WouldRefuse || asOwner.AlreadyShared != 1 {
		t.Errorf("owner: downgrades=%+v refuse=%t (%s) alreadyShared=%d", asOwner.PredictedDowngrades, asOwner.WouldRefuse, asOwner.RefusalReason, asOwner.AlreadyShared)
	}
	asMember := setup(false)
	if len(asMember.PredictedDowngrades) != 1 || !asMember.WouldRefuse {
		t.Errorf("member: downgrades=%+v refuse=%t", asMember.PredictedDowngrades, asMember.WouldRefuse)
	}
}

func TestNarrowUserRequestCountsAsChangeButIsNotRefused(t *testing.T) {
	// The grantee may manage the workspace, in which case the server raises the
	// request to full privileges. A rule that equals a narrower request is
	// therefore counted as a change — and a rule that exceeds it is reported,
	// not refused: for a manager it stays as it is.
	b := newBackend(t)
	b.graph(3, 900)
	b.actors[nodeID(1)].access[granteeN] = privs{View: true}               // equals the request
	b.actors[nodeID(2)].access[granteeN] = fullPrivs                       // a manager's rule
	b.actors[nodeID(3)].access[granteeN] = privs{View: true, Modify: true} // more than asked
	h := &human{supported: true, accept: true}
	s := connect(t, b, oauth, h)
	view := map[string]any{"privs": map[string]any{"view": true}}
	dry, _, _ := s.call(view)
	if dry.AlreadyShared != 0 || dry.ExpectedOwnerEmail.Total != 3 || !dry.NeedsHumanConfirmation {
		t.Errorf("alreadyShared=%d estimate=%+v", dry.AlreadyShared, dry.ExpectedOwnerEmail)
	}
	if dry.WouldRefuse || len(dry.PredictedDowngrades) != 0 || len(dry.PossibleReductions) != 2 {
		t.Fatalf("refuse=%t (%s) downgrades=%d possibleReductions=%d", dry.WouldRefuse, dry.RefusalReason, len(dry.PredictedDowngrades), len(dry.PossibleReductions))
	}
	res, text, isErr := s.call(map[string]any{"privs": view["privs"], "confirm": true, "confirmToken": dry.ConfirmToken})
	if isErr || res.Mode != "applied" || len(h.prompts) != 1 || len(b.saves) != 1 {
		t.Fatalf("the share should ask and apply: err=%t prompts=%d saves=%v text=%s", isErr, len(h.prompts), b.saves, text)
	}

	// The same request for everything is provably unchanged where it is stored.
	b2 := newBackend(t)
	b2.graph(2, 900)
	b2.actors[nodeID(1)].access[granteeN] = fullPrivs
	b2.actors[nodeID(2)].access[granteeN] = fullPrivs
	full, _, _ := connect(t, b2, oauth, nil).call(map[string]any{"privs": map[string]any{"view": true, "modify": true, "remove": true}})
	if full.AlreadyShared != 2 || full.ExpectedOwnerEmail.Total != 0 {
		t.Errorf("full request: alreadyShared=%d estimate=%+v", full.AlreadyShared, full.ExpectedOwnerEmail)
	}
}

func TestGraphChangedWhileTheUserWasConfirming(t *testing.T) {
	b := newBackend(t)
	b.graph(2, 900)
	h := &human{supported: true, accept: true}
	h.during = func() { // someone places another foreign-owned actor meanwhile
		b.mu.Lock()
		defer b.mu.Unlock()
		b.add(&fakeActor{id: nodeID(99), title: "Late", owner: 901})
		b.placed[layerA] = append(b.placed[layerA], nodeID(99))
	}
	res, text, isErr := connect(t, b, oauth, h).share(nil)
	if !isErr || !strings.Contains(text, "changed while the user was confirming") {
		t.Fatalf("a forecast that moved under the prompt must not be written, got: %s", text)
	}
	if res.Mode != "dryRun" || res.ExpectedOwnerEmail.Total != 3 || res.ConfirmToken == "" {
		t.Errorf("the reply must be the fresh dry run: mode=%q estimate=%+v", res.Mode, res.ExpectedOwnerEmail)
	}
	b.noWrite(t)
}

func TestRootWithoutModifyIsRefusedBeforeAnyWrite(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.actors[rootID].callerPrivs = &privs{View: true}
	h := &human{supported: true, accept: true}
	s := connect(t, b, oauth, h)
	dry, _, _ := s.call(nil)
	if !dry.WouldRefuse || dry.ConfirmToken != "" {
		t.Fatalf("refuse=%t token=%q", dry.WouldRefuse, dry.ConfirmToken)
	}
	_, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": "x"})
	if !isErr || !strings.Contains(text, "no modify access to the root") || len(h.prompts) != 0 {
		t.Fatalf("expected the root-modify refusal without a prompt, got: %s", text)
	}
	b.noWrite(t)
}

func TestWaitBudgetIsCheckedBeforeEachReRead(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.applyAfter = 1 << 30
	s := connect(t, b, oauth, nil)
	dry, _, _ := s.call(nil)
	// The budget is already spent when the first verification pass is due: no
	// re-read may start.
	prev := timeNow
	base := prev()
	calls := 0
	timeNow = func() time.Time { // every look at the clock is 30 s later: more than the wait
		calls++
		return base.Add(time.Duration(calls) * 30 * time.Second)
	}
	t.Cleanup(func() { timeNow = prev })
	before := 0
	res, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
	timeNow = prev
	if isErr || !res.TimedOut || res.CoveredCount != nil || !strings.Contains(res.Next, "Do NOT send it again") {
		t.Fatalf("err=%t timedOut=%t covered=%v text=%s", isErr, res.TimedOut, res.CoveredCount, text)
	}
	_ = before
	if b.passes != 0 {
		t.Errorf("%d verification pass(es) started after the budget ran out", b.passes)
	}
	if len(b.saves) != 1 {
		t.Errorf("saves = %v", b.saves)
	}
}

func TestMemberGranteeWithTheSameRuleChangesNothing(t *testing.T) {
	// The live regression: everything is already shared view-only with an
	// ordinary member. A repeat must be free: nothing changes, nobody is asked.
	b := newBackend(t)
	b.graph(7, 900)
	b.granteeRoles = []int{3}
	for _, a := range b.actors {
		a.access[granteeN] = privs{View: true}
	}
	h := &human{supported: true, accept: true}
	s := connect(t, b, oauth, h)
	view := map[string]any{"privs": map[string]any{"view": true}}
	dry, _, _ := s.call(view)
	if dry.WouldChange != 0 || dry.AlreadyShared != 9 || dry.ExpectedOwnerEmail.Total != 0 || dry.NeedsHumanConfirmation {
		t.Fatalf("wouldChange=%d alreadyShared=%d estimate=%+v", dry.WouldChange, dry.AlreadyShared, dry.ExpectedOwnerEmail)
	}
	if dry.Grantee["role"] != "member" || dry.Grantee["roleSource"] != roleSourceAPI {
		t.Errorf("grantee = %+v", dry.Grantee)
	}
	// One actor is added: only that one is counted.
	b.add(&fakeActor{id: nodeID(99), title: "New", owner: 900})
	b.placed[layerA] = append(b.placed[layerA], nodeID(99))
	dry, _, _ = s.call(view)
	if dry.WouldChange != 1 || dry.ExpectedOwnerEmail.Total != 1 {
		t.Errorf("after adding one actor: wouldChange=%d total=%d", dry.WouldChange, dry.ExpectedOwnerEmail.Total)
	}
	if len(h.prompts) != 0 {
		t.Errorf("dry runs must not prompt: %v", h.prompts)
	}
	b.noWrite(t)

	// A guest is not a manager either.
	b.granteeRoles = []int{4}
	if dry, _, _ = s.call(view); dry.WouldChange != 1 || dry.Grantee["role"] != "guest" {
		t.Errorf("guest: wouldChange=%d grantee=%+v", dry.WouldChange, dry.Grantee)
	}
}

func TestManagerGranteeIsForecastWithFullPrivileges(t *testing.T) {
	b := newBackend(t)
	b.graph(3, 900)
	b.granteeRoles = []int{2}                                // admin: the API saves view+modify+remove
	b.actors[nodeID(1)].access[granteeN] = privs{View: true} // will be raised → changes
	b.actors[nodeID(2)].access[granteeN] = fullPrivs         // already what the API saves → unchanged
	res, _, _ := connect(t, b, oauth, nil).call(map[string]any{"privs": map[string]any{"view": true}})
	// Foreign-owned: node 1 (raised) and node 3 (new) change, node 2 does not.
	if res.ExpectedOwnerEmail.Total != 2 || res.AlreadyShared != 1 {
		t.Errorf("total=%d alreadyShared=%d, want 2 and 1", res.ExpectedOwnerEmail.Total, res.AlreadyShared)
	}
	if res.WouldRefuse || len(res.PredictedDowngrades) != 0 || len(res.PossibleReductions) != 0 {
		t.Errorf("a manager's full rule is not reduced: refuse=%t downgrades=%d reductions=%d",
			res.WouldRefuse, len(res.PredictedDowngrades), len(res.PossibleReductions))
	}
	if res.Grantee["role"] != "admin" {
		t.Errorf("grantee = %+v", res.Grantee)
	}
}

func TestUnreadableGranteeRoleIsCountedConservatively(t *testing.T) {
	for name, roles := range map[string][]int{"no roles reported": nil, "unknown role id": {9}} {
		t.Run(name, func(t *testing.T) {
			b := newBackend(t)
			b.graph(2, 900)
			b.granteeRoles = roles
			for _, a := range b.actors {
				a.access[granteeN] = privs{View: true}
			}
			res, _, _ := connect(t, b, oauth, nil).call(map[string]any{"privs": map[string]any{"view": true}})
			if res.AlreadyShared != 0 || res.ExpectedOwnerEmail.Total != 2 || !res.NeedsHumanConfirmation {
				t.Errorf("alreadyShared=%d estimate=%+v", res.AlreadyShared, res.ExpectedOwnerEmail)
			}
			if res.Grantee["role"] != "unknown" || res.Grantee["roleSource"] != roleSourceUnreadable {
				t.Errorf("grantee = %+v", res.Grantee)
			}
		})
	}
}

func TestMemberNarrowerRequestIsARefusedReduction(t *testing.T) {
	b := newBackend(t)
	b.graph(2, callerID)
	b.granteeRoles = []int{3}
	b.actors[nodeID(1)].access[granteeN] = privs{View: true, Modify: true}
	s := connect(t, b, oauth, nil)
	dry, _, _ := s.call(map[string]any{"privs": map[string]any{"view": true}})
	if !dry.WouldRefuse || len(dry.PredictedDowngrades) != 1 {
		t.Fatalf("refuse=%t downgrades=%+v", dry.WouldRefuse, dry.PredictedDowngrades)
	}
	_, text, isErr := s.call(map[string]any{"privs": map[string]any{"view": true}, "confirm": true, "confirmToken": "x"})
	if !isErr || !strings.Contains(text, "would REDUCE") {
		t.Fatalf("got: %s", text)
	}
	b.noWrite(t)
}

// newProcess forgets the per-process key, as a freshly started server would.
func newProcess(t *testing.T) {
	t.Helper()
	tokenKeyOnce, tokenKey = sync.Once{}, nil
}

func TestConfirmTokenSurvivesAnotherProcessOfTheSameCaller(t *testing.T) {
	t.Setenv(EnvShareEmails, policyAsk) // an API-key instance counts every owner; the token check must be what refuses
	b := newBackend(t)
	b.graph(2, callerID)
	b.actors[layerB] = nil
	delete(b.actors, layerB)
	srv := httptest.NewServer(http.HandlerFunc(b.handler))
	t.Cleanup(srv.Close)
	// A second origin serving the same data: another environment for the token.
	other := httptest.NewServer(http.HandlerFunc(b.handler))
	t.Cleanup(other.Close)
	prevStateless, prevPoll := ecore.IsStateless(), pollInterval
	ecore.SetStateless(true)
	pollInterval = time.Millisecond
	t.Cleanup(func() { ecore.SetStateless(prevStateless); pollInterval = prevPoll })

	instance := func(auth, origin, ws string) *session {
		newProcess(t) // every instance is its own process
		ctx := apiclient.WithWorkspaceID(apiclient.WithAuthorization(apiclient.WithBaseURL(context.Background(), origin), auth), ws)
		return &session{t: t, b: b, h: &human{}, ctx: ctx, auth: auth}
	}
	// The fake serves workspace "ws" only under that id; a second workspace id
	// reaches the same graph through the actor routes, which need none.
	dry, text, isErr := instance(oauth, srv.URL, "ws").call(nil)
	if isErr || dry.ConfirmToken == "" {
		t.Fatalf("dry run failed: %s", text)
	}
	confirm := map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken}

	for name, inst := range map[string]*session{
		"another credential": instance(oauth+"2", srv.URL, "ws"), // same user, another token
		"an API key":         instance("Bearer key", srv.URL, "ws"),
		"another origin":     instance(oauth, other.URL, "ws"),
	} {
		_, text, isErr := inst.call(confirm)
		if !isErr || !strings.Contains(text, "does not match this share") {
			t.Errorf("%s: the token must be refused, got: %s", name, text)
		}
		b.noWrite(t)
	}
	if string(tokenKeyFor(oauth, srv.URL, "ws")) == string(tokenKeyFor(oauth, srv.URL, "ws2")) {
		t.Error("another workspace must derive another key")
	}
	if checkToken(tokenKeyFor(oauth, srv.URL, "ws2"), dry.ConfirmToken, "x") == "" {
		t.Error("a token must not verify under another workspace's key")
	}

	// The same caller in a fresh process: accepted, one write.
	res, text, isErr := instance(oauth, srv.URL, "ws").call(confirm)
	if isErr || res.Mode != "applied" || len(b.saves) != 1 {
		t.Fatalf("the same caller's token must be accepted by another process: err=%t saves=%v text=%s", isErr, b.saves, text)
	}
	if strings.Contains(text, "sig") && strings.Contains(text, oauth) {
		t.Error("the credential must never appear in the result")
	}
}

func TestTokenKeyDerivation(t *testing.T) {
	base := tokenKeyFor("Simulator a", "https://api.example/papi/1.0", "WS-1")
	if len(base) != 32 {
		t.Fatalf("key length = %d", len(base))
	}
	if string(base) != string(tokenKeyFor("Simulator a", "https://api.example/papi/1.0/", "ws-1")) {
		t.Error("a trailing slash or the case of the workspace id must not change the key")
	}
	for name, k := range map[string][]byte{
		"credential": tokenKeyFor("Simulator b", "https://api.example/papi/1.0", "ws-1"),
		"origin":     tokenKeyFor("Simulator a", "https://api2.example/papi/1.0", "ws-1"),
		"workspace":  tokenKeyFor("Simulator a", "https://api.example/papi/1.0", "ws-2"),
		"shifted":    tokenKeyFor("Simulator ahttps://api.example/papi/1.0", "", "ws-1"),
	} {
		if string(k) == string(base) {
			t.Errorf("a different %s must give a different key", name)
		}
	}
	// Without a credential the key is the per-process one.
	newProcess(t)
	first := tokenKeyFor("", "https://api.example", "ws")
	if string(first) != string(tokenKeyFor(" ", "https://other.example", "ws2")) {
		t.Error("the fallback key is one per process")
	}
	newProcess(t)
	if string(first) == string(tokenKeyFor("", "https://api.example", "ws")) {
		t.Error("a new process must draw a new fallback key")
	}
}

func TestClippedShareConvergesToNoChange(t *testing.T) {
	// The caller only has view on X (owned by 900). A view+modify share is
	// clipped to view there. Once that is written, a repeat changes nothing and
	// must not ask anyone again.
	b := newBackend(t)
	b.graph(1, 900)
	b.granteeRoles = []int{3}
	b.actors[nodeID(1)].callerPrivs = &privs{View: true}
	h := &human{supported: true, accept: true}
	s := connect(t, b, oauth, h)
	res, text, isErr := s.share(nil)
	if isErr || res.Mode != "applied" || len(h.prompts) != 1 || len(b.saves) != 1 {
		t.Fatalf("first share: err=%t prompts=%d saves=%v text=%s", isErr, len(h.prompts), b.saves, text)
	}
	if got := b.actors[nodeID(1)].access[granteeN]; got != (privs{View: true}) {
		t.Fatalf("the fake worker should have clipped the grant to view, got %+v", got)
	}
	again, _, _ := s.call(nil)
	if again.WouldChange != 0 || again.AlreadyShared != 3 || again.ExpectedOwnerEmail.Total != 0 || again.NeedsHumanConfirmation {
		t.Fatalf("repeat: wouldChange=%d alreadyShared=%d estimate=%+v", again.WouldChange, again.AlreadyShared, again.ExpectedOwnerEmail)
	}
	if again.WouldRefuse || len(again.PredictedDowngrades) != 0 {
		t.Errorf("repeat must not be refused: %s", again.RefusalReason)
	}
	// And applying the repeat asks nobody.
	if _, _, isErr := s.call(map[string]any{"confirm": true, "confirmToken": again.ConfirmToken}); isErr || len(h.prompts) != 1 {
		t.Errorf("repeat apply: err=%t prompts=%d, want no new prompt", isErr, len(h.prompts))
	}
}

func TestClippedShareIsNotSettledWhenFormRulesCouldWidenTheClip(t *testing.T) {
	// X's form has a rule on "all actors of the form" that grants modify. If it
	// names the caller or one of their groups, the worker's clip includes modify
	// although `privs` shows view only — the row would then be rewritten. That
	// cannot be ruled out from here, so the row counts as a change.
	b := newBackend(t)
	b.graph(1, 900)
	b.granteeRoles = []int{3}
	x := b.actors[nodeID(1)]
	x.callerPrivs = &privs{View: true}
	x.access[granteeN] = privs{View: true}
	for _, id := range []string{rootID, layerA} {
		b.actors[id].access[granteeN] = privs{View: true, Modify: true}
	}
	formRule := func(p privs) []map[string]any {
		return []map[string]any{{"userId": 555, "userType": "group", "saId": 55, "privs": p}}
	}
	x.formRules = formRule(privs{View: true, Modify: true})
	res, _, _ := connect(t, b, oauth, nil).call(nil)
	if res.WouldChange != 1 || res.ExpectedOwnerEmail.Total != 1 {
		t.Errorf("a form-wide modify rule: wouldChange=%d total=%d, want 1 and 1", res.WouldChange, res.ExpectedOwnerEmail.Total)
	}
	// A form-wide rule that adds nothing the request asks for does not matter.
	x.formRules = formRule(privs{View: true, Remove: true})
	res, _, _ = connect(t, b, oauth, nil).call(nil)
	if res.WouldChange != 0 || res.ExpectedOwnerEmail.Total != 0 {
		t.Errorf("an irrelevant form-wide rule: wouldChange=%d total=%d, want 0 and 0", res.WouldChange, res.ExpectedOwnerEmail.Total)
	}
	// Asking for remove as well brings that rule back into play.
	res, _, _ = connect(t, b, oauth, nil).call(map[string]any{"privs": map[string]any{"view": true, "modify": true, "remove": true}})
	if res.ExpectedOwnerEmail.Total != 1 {
		t.Errorf("request with remove: total=%d, want 1", res.ExpectedOwnerEmail.Total)
	}
}

func TestSystemFormDefaultRuleDoesNotWidenTheClip(t *testing.T) {
	// The live case: X is an actor of a system form, whose default form-wide
	// rule belongs to the system user (id 0) with every privilege. The worker
	// never counts that rule as the sharer's. Caller: view only; grantee: view;
	// request view+modify ⇒ the worker writes view again ⇒ nothing changes.
	b := newBackend(t)
	b.graph(1, 991)
	b.granteeRoles = []int{3}
	x := b.actors[nodeID(1)]
	x.callerPrivs = &privs{View: true}
	x.access[callerID] = privs{View: true}
	x.access[991] = fullPrivs
	x.access[granteeN] = privs{View: true}
	for _, id := range []string{rootID, layerA} {
		b.actors[id].access[granteeN] = privs{View: true, Modify: true}
	}
	system := map[string]any{"userId": 0, "userType": "system", "name": "Simulator", "privs": fullPrivs}
	x.formRules = []map[string]any{system}
	h := &human{supported: true, accept: true}
	res, _, _ := connect(t, b, oauth, h).call(nil)
	if res.WouldChange != 0 || res.AlreadyShared != 3 || res.ExpectedOwnerEmail.Total != 0 || res.NeedsHumanConfirmation {
		t.Fatalf("system default: wouldChange=%d alreadyShared=%d estimate=%+v", res.WouldChange, res.AlreadyShared, res.ExpectedOwnerEmail)
	}

	// Another person's form-wide rule is not the caller's either.
	x.formRules = []map[string]any{system, {"userId": 4444, "userType": "user", "privs": fullPrivs}}
	if res, _, _ = connect(t, b, oauth, h).call(nil); res.WouldChange != 0 {
		t.Errorf("someone else's form-wide rule: wouldChange=%d, want 0", res.WouldChange)
	}
	// The caller's own form-wide rule is: the worker's clip then includes modify.
	x.formRules = []map[string]any{system, {"userId": callerID, "userType": "user", "privs": fullPrivs}}
	if res, _, _ = connect(t, b, oauth, h).call(nil); res.WouldChange != 1 || res.ExpectedOwnerEmail.Total != 1 {
		t.Errorf("the caller's form-wide rule: wouldChange=%d total=%d, want 1 and 1", res.WouldChange, res.ExpectedOwnerEmail.Total)
	}
	// With an API key the caller is not identified: a user rule may be theirs.
	x.formRules = []map[string]any{system, {"userId": 4444, "userType": "user", "privs": fullPrivs}}
	key, _, _ := connect(t, b, "Bearer key", h).call(nil)
	x.formRules = []map[string]any{system}
	keySystemOnly, _, _ := connect(t, b, "Bearer key", h).call(nil)
	if key.WouldChange != keySystemOnly.WouldChange+1 {
		t.Errorf("API key: a user form-wide rule must count (%d), the system one must not (%d)", key.WouldChange, keySystemOnly.WouldChange)
	}
	if len(h.prompts) != 0 {
		t.Errorf("dry runs must not prompt: %d", len(h.prompts))
	}
}

func TestByDefaultAShareThatEmailsOwnersIsRefused(t *testing.T) {
	// Unset, empty and anything that is not exactly "ask" mean refuse.
	for _, setting := range []string{"", "refuse", "yes", "true", "1", "allow", "asks", "ask me"} {
		for _, canAsk := range []bool{true, false} {
			t.Run(fmt.Sprintf("%q/elicitation=%t", setting, canAsk), func(t *testing.T) {
				b := newBackend(t)
				b.graph(4, 900, 900, 901, callerID)
				h := &human{supported: canAsk, accept: true}
				s := connectPolicy(t, b, oauth, h, setting)

				// The dry run says it up front, so the model need not try.
				dry, text, isErr := s.call(nil)
				if isErr {
					t.Fatalf("dry run failed: %s", text)
				}
				if dry.EmailPolicy != policyRefuse || !dry.WouldRefuse || dry.NeedsHumanConfirmation || dry.ConfirmToken != "" {
					t.Fatalf("policy=%q refuse=%t needsHuman=%t token=%q", dry.EmailPolicy, dry.WouldRefuse, dry.NeedsHumanConfirmation, dry.ConfirmToken)
				}
				for _, want := range []string{
					"would e-mail 2 other people", "3 \"Access changed\" e-mail(s)", "nick900 (user 900): 2", "nick901 (user 901): 1",
					"does not make shares that e-mail other people", "Simulator web UI", "SIMULATOR_SHARE_EMAILS=ask",
				} {
					if !strings.Contains(dry.RefusalReason, want) {
						t.Errorf("refusalReason lacks %q: %s", want, dry.RefusalReason)
					}
				}
				if !strings.Contains(dry.Next, "confirm=true would be refused") {
					t.Errorf("next = %q", dry.Next)
				}

				// confirm is refused whatever is passed along.
				for _, extra := range []map[string]any{
					{},
					{"confirmToken": "9999999999.deadbeef"},
					{"emailPolicy": "ask", "SIMULATOR_SHARE_EMAILS": "ask", "shareEmails": "ask", "force": true},
				} {
					args := map[string]any{"confirm": true}
					for k, v := range extra {
						args[k] = v
					}
					_, text, isErr := s.call(args)
					if !isErr || !strings.HasPrefix(text, "[Refused]") || !strings.Contains(text, "does not make shares that e-mail other people") {
						t.Errorf("confirm %v: want the default refusal, got: %s", extra, text)
					}
				}
				if len(h.prompts) != 0 {
					t.Errorf("under the default nobody is asked, got %d prompt(s)", len(h.prompts))
				}
				b.noWrite(t)
			})
		}
	}
}

func TestAskSettingIsReadCaseInsensitively(t *testing.T) {
	for _, setting := range []string{"ask", "ASK", " Ask "} {
		b := newBackend(t)
		b.graph(1, 900)
		h := &human{supported: true, accept: true}
		res, text, isErr := connectPolicy(t, b, oauth, h, setting).share(nil)
		if isErr || res.Mode != "applied" || res.EmailPolicy != policyAsk || len(h.prompts) != 1 || len(b.saves) != 1 {
			t.Errorf("%q: err=%t mode=%q policy=%q prompts=%d saves=%v text=%s", setting, isErr, res.Mode, res.EmailPolicy, len(h.prompts), b.saves, text)
		}
	}
}

func TestShareThatEmailsNobodyWorksUnderEitherSetting(t *testing.T) {
	for _, setting := range []string{"", "refuse", "ask"} {
		b := newBackend(t)
		b.graph(3, callerID)
		h := &human{supported: false}
		s := connectPolicy(t, b, oauth, h, setting)
		dry, _, _ := s.call(nil)
		if dry.WouldRefuse || dry.NeedsHumanConfirmation || dry.ConfirmToken == "" {
			t.Fatalf("%q: refuse=%t (%s) needsHuman=%t", setting, dry.WouldRefuse, dry.RefusalReason, dry.NeedsHumanConfirmation)
		}
		res, text, isErr := s.call(map[string]any{"confirm": true, "confirmToken": dry.ConfirmToken})
		if isErr || res.Mode != "applied" || len(b.saves) != 1 || len(h.prompts) != 0 {
			t.Errorf("%q: err=%t mode=%q saves=%v text=%s", setting, isErr, res.Mode, b.saves, text)
		}
	}
}

func TestDefaultRefusalCountsAnUnknownOwnerAsAtLeastOnePerson(t *testing.T) {
	b := newBackend(t)
	b.graph(2, 900, 0) // one actor of 900, one whose owner is not reported
	dry, _, _ := connectPolicy(t, b, oauth, nil, "").call(nil)
	if !dry.WouldRefuse || !strings.Contains(dry.RefusalReason, "at least 2 other people") ||
		!strings.Contains(dry.RefusalReason, "owner not determined: 1") {
		t.Errorf("refusalReason = %s", dry.RefusalReason)
	}
	b.noWrite(t)
}

func TestDefaultRefusalExplainsAnAPIKeyCount(t *testing.T) {
	// With an API key the caller is not identifiable, so even a graph that is
	// entirely the caller's own counts as e-mails and is refused by default.
	// The refusal has to say why, or it reads as a wrong count.
	b := newBackend(t)
	b.graph(2, callerID)
	s := connectPolicy(t, b, "Bearer key", &human{supported: true, accept: true}, "")
	dry, _, _ := s.call(nil)
	if !dry.WouldRefuse || !strings.Contains(dry.RefusalReason, "API key") || !strings.Contains(dry.RefusalReason, "an OAuth login does") {
		t.Fatalf("refuse=%t reason=%s", dry.WouldRefuse, dry.RefusalReason)
	}
	_, text, isErr := s.call(map[string]any{"confirm": true})
	if !isErr || !strings.Contains(text, "API key") {
		t.Errorf("confirm: %s", text)
	}
	b.noWrite(t)
	// The same graph with an OAuth login is the caller's own: it just shares.
	res, text, isErr := connectPolicy(t, b, oauth, nil, "").share(nil)
	if isErr || res.Mode != "applied" {
		t.Errorf("OAuth: err=%t text=%s", isErr, text)
	}
}
