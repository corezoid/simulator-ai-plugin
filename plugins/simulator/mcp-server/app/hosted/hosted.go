// Package hosted serves a stateless simulator MCP server over streamable HTTP
// for remote (hosted) deployments such as mcp.simulator.company.
//
// The route set, OAuth discovery and Authorization handling match the hosted
// server that previously lived inside claude-code-api, so existing clients keep
// working when the public host moves to this package:
//
//	/mcp                                              no scope
//	/mcp/workspaces/{workspace_id}                    workspace scope
//	/mcp/workspaces/{workspace_id}/actors/{actor_id}  workspace + actor scope
//	/.well-known/oauth-protected-resource[/...]       RFC 9728 metadata
//	/healthz                                          load-balancer probe
//
// Every request carries the caller's own token. Nothing is stored server-side:
// no sessions, no credentials, no .env. The server passed in must be built with
// mcpserver.New(Options{Stateless: true}), which also leaves out the
// .env-mutating helper tools (login / set-workspace / set-environment).
package hosted

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/app/mcpserver"
	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/tools"
	"github.com/mark3labs/mcp-go/server"
)

// Config configures the hosted HTTP handler.
type Config struct {
	// EndpointPath is the MCP endpoint; defaults to "/mcp".
	EndpointPath string

	// ResourceURL is this server's canonical public URL (e.g.
	// "https://mcp.simulator.company"), advertised as the RFC 9728 protected
	// resource. Together with AuthServerURL it enables OAuth discovery:
	// anonymous requests get a 401 pointing at the metadata document. Leaving
	// either empty disables discovery, but requests without Authorization are
	// still refused with a plain 401 — the hosted server never serves anonymous
	// tool calls.
	ResourceURL string

	// AuthServerURL is the OAuth authorization server advertised in the
	// metadata (e.g. "https://account.corezoid.com").
	AuthServerURL string

	// AccountURL enables per-workspace API URL resolution on the
	// /mcp/workspaces/... routes (workspace → sim_client → redirect_uri).
	// Empty disables it: every request uses FallbackURL.
	AccountURL string

	// FallbackURL is the Simulator API base used when no per-workspace URL was
	// resolved (e.g. "https://mw.simulator.company"); "/papi/1.0" is appended
	// when missing. Empty leaves the choice to the mcpserver profile. Its host
	// and sibling subdomains form the default resolver allowlist.
	FallbackURL string

	// ResolverAllowedOrigins extends the resolver allowlist with on-prem
	// Simulators on their own domains ("https://sim.customer.com",
	// "https://*.customer.com").
	ResolverAllowedOrigins []string

	// Insecure skips TLS verification on Account lookups (self-signed on-prem
	// gateways only).
	Insecure bool

	// OpenAIAppsChallenge, when set, is served verbatim as text/plain at
	// /.well-known/openai-apps-challenge — the domain-verification token the
	// OpenAI plugin directory asks the MCP host to publish. It is public by
	// design; an unset value leaves the path a 404.
	OpenAIAppsChallenge string

	// MaxConcurrentPerToken caps the requests one caller (Authorization
	// header) may have in flight; more get 429. 0 means the default (4), a
	// negative value disables the limit.
	MaxConcurrentPerToken int

	// TokenVerify asks AuthServerURL whether the caller's token is alive:
	// "observe" only logs the verdict, "enforce" refuses a rejected token with
	// 401. Any other value keeps the check off.
	TokenVerify string

	// AccessLog writes one line per MCP request (method, tool, status,
	// is_error, duration, caller hash, User-Agent; no token, arguments or
	// results).
	AccessLog bool
}

const (
	headerControlEventsContext = "control-events-context"
	healthzPath                = "/healthz"
	openAIChallengePath        = "/.well-known/openai-apps-challenge"
	// heartbeatInterval keeps load-balancer idle timeouts from cutting
	// long-running tool calls that stream their response.
	heartbeatInterval = 30 * time.Second
)

// NewHandler wraps s (built with Stateless: true) into the full hosted HTTP
// handler described in the package comment.
func NewHandler(s *server.MCPServer, cfg Config) http.Handler {
	s.DeleteTools(hostedOmittedTools...)
	addToolTitles(s)
	applyHostedDescriptions(s)
	if cfg.AccessLog {
		s.Use(accessToolMiddleware)
		hooks := s.GetHooks()
		if hooks == nil {
			hooks = &server.Hooks{}
			server.WithHooks(hooks)(s)
		}
		hooks.AddBeforeAny(accessMethodHook)
	}
	endpoint := strings.TrimRight(cfg.EndpointPath, "/")
	if endpoint == "" {
		endpoint = "/mcp"
	}

	// Stateless: no Mcp-Session-Id is issued or required, so any replica can
	// serve any request.
	streamSrv := server.NewStreamableHTTPServer(s,
		server.WithEndpointPath(endpoint),
		server.WithHTTPContextFunc(httpContextFunc),
		server.WithStateLess(true),
		server.WithHeartbeatInterval(heartbeatInterval),
	)

	fallbackURL := normalizeSimulatorAPIURL(cfg.FallbackURL)
	var resolver *apiURLResolver
	if cfg.AccountURL != "" {
		allowed := resolverAllowlist(cfg.FallbackURL, cfg.ResolverAllowedOrigins)
		resolver = newAPIURLResolver(cfg.AccountURL, cfg.Insecure, allowed)
	}
	oauth := newOAuthConfig(cfg.ResourceURL, cfg.AuthServerURL)

	limiter := newTokenLimiter(cfg.MaxConcurrentPerToken)
	var verifier *tokenVerifier
	if (cfg.TokenVerify == "observe" || cfg.TokenVerify == "enforce") && cfg.AuthServerURL != "" {
		verifier = newTokenVerifier(strings.TrimRight(cfg.AuthServerURL, "/")+"/face/api/1/workspaces", cfg.TokenVerify == "enforce")
	}

	mux := http.NewServeMux()
	if oauth.enabled() {
		mux.Handle(oauth.metaPath, oauth.handler)
	}
	logged := func(route string, h http.Handler) http.Handler {
		if cfg.AccessLog {
			return accessLog(route, h)
		}
		return h
	}
	mux.Handle(endpoint, logged("bare", requireAuth(limiter.limit(defaultBaseURLHandler(streamSrv, fallbackURL)), oauth, verifier)))
	scoped := limiter.limit(scopedHandler(streamSrv, endpoint, resolver, fallbackURL))
	mux.Handle(endpoint+"/workspaces/{workspace_id}", logged("workspace", requireAuth(scoped, oauth, verifier)))
	mux.Handle(endpoint+"/workspaces/{workspace_id}/actors/{actor_id}", logged("actor", requireAuth(scoped, oauth, verifier)))
	if tok := strings.TrimSpace(cfg.OpenAIAppsChallenge); tok != "" {
		mux.HandleFunc(openAIChallengePath, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(tok))
		})
	}
	mux.HandleFunc(healthzPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// httpContextFunc forwards the caller's own token and UI context onto ctx for
// every tool call. Workspace, actor and API base URL come from the URL path
// (scopedHandler), never from client headers: a header-chosen base URL would
// let a client point another caller's credentials at an arbitrary host.
func httpContextFunc(ctx context.Context, r *http.Request) context.Context {
	if auth := normalizeAuthorization(r.Header.Get("Authorization")); auth != "" {
		ctx = mcpserver.WithAuthorization(ctx, auth)
	}
	if uiCtx := r.Header.Get(headerControlEventsContext); uiCtx != "" {
		ctx = mcpserver.WithUIContext(ctx, uiCtx)
	}
	return ctx
}

// requireAuth refuses requests without a usable Authorization header before
// they reach the MCP stack: with the RFC 9728 challenge when discovery is
// configured, with a plain 401 otherwise. With a verifier it also refuses a
// token the authorization server rejects.
func requireAuth(inner http.Handler, oauth oauthConfig, verifier *tokenVerifier) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := normalizeAuthorization(r.Header.Get("Authorization"))
		if auth == "" {
			if oauth.enabled() {
				oauth.challenge(w)
				return
			}
			http.Error(w, "authorization required", http.StatusUnauthorized)
			return
		}
		if verifier != nil {
			verdict := verifier.verify(r.Context(), strings.TrimPrefix(auth, "Simulator "))
			accessTokenVerdict(r.Context(), verdict)
			if verdict == tokenInvalid && verifier.enforce {
				oauth.refuseToken(w)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// defaultBaseURLHandler pins the bare endpoint to the fallback Simulator URL.
func defaultBaseURLHandler(next http.Handler, fallbackURL string) http.Handler {
	if fallbackURL == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.Clone(mcpserver.WithBaseURL(r.Context(), fallbackURL)))
	})
}

// scopedHandler serves /mcp/workspaces/{workspace_id}[/actors/{actor_id}]:
// workspace and actor come from the path, the API base URL from the resolver
// (per caller, allowlisted) or the fallback. The path is rewritten to the
// canonical endpoint, which the streamable transport matches exactly.
func scopedHandler(next http.Handler, endpoint string, resolver *apiURLResolver, fallbackURL string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsID := strings.TrimSpace(r.PathValue("workspace_id"))
		if wsID == "" {
			http.NotFound(w, r)
			return
		}
		ctx := mcpserver.WithWorkspaceID(r.Context(), wsID)
		if actorID := strings.TrimSpace(r.PathValue("actor_id")); actorID != "" {
			ctx = mcpserver.WithActorID(ctx, actorID)
		}

		baseURL := ""
		if resolver != nil {
			// A failed or refused resolution is not an error for the caller: the
			// request proceeds against the fallback, as for "no mapping". The log
			// line is how operators find on-prem workspaces missing from
			// ResolverAllowedOrigins.
			var err error
			baseURL, err = resolver.resolve(r.Context(), wsID, normalizeAuthorization(r.Header.Get("Authorization")))
			if err != nil {
				log.Printf("hosted: workspace %s: API URL resolution failed, using fallback: %v", wsID, err)
			}
		}
		if baseURL == "" {
			baseURL = fallbackURL
		}
		if baseURL != "" {
			ctx = mcpserver.WithBaseURL(ctx, baseURL)
		}

		r2 := r.Clone(ctx)
		r2.URL.Path = endpoint
		r2.URL.RawPath = ""
		next.ServeHTTP(w, r2)
	})
}

// normalizeAuthorization converts the incoming Authorization header into the
// "Simulator <token>" form the Simulator API expects. MCP clients send
// "Bearer <token>"; some send the bare token or "Simulator <token>".
//
// A scheme with no token ("Bearer", "Bearer ") is no credential at all. HTTP
// stacks trim the trailing space, so without the scheme check a bare "Bearer"
// would be taken for a token and the request would pass requireAuth.
func normalizeAuthorization(raw string) string {
	fields := strings.Fields(raw)
	switch {
	case len(fields) == 0:
		return ""
	case len(fields) == 1:
		if isAuthScheme(fields[0]) {
			return ""
		}
		return "Simulator " + fields[0]
	case isAuthScheme(fields[0]):
		return "Simulator " + strings.Join(fields[1:], " ")
	default:
		return "Simulator " + strings.Join(fields, " ")
	}
}

func isAuthScheme(s string) bool {
	return strings.EqualFold(s, "Bearer") || strings.EqualFold(s, "Simulator")
}

// normalizeSimulatorAPIURL ensures the base URL carries a /papi/<version>
// segment, since the API client appends tool paths directly to it.
func normalizeSimulatorAPIURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	if !strings.Contains(s, "/papi/") {
		s += "/papi/1.0"
	}
	return s
}

// oauthConfig is the RFC 9728 protected-resource side of OAuth discovery.
// Token issuance, DCR and PKCE live on the authorization server; this server
// never proxies the flow and never stores tokens.
type oauthConfig struct {
	metaPath string
	metaURL  string
	handler  http.Handler
}

func newOAuthConfig(resourceURL, authServerURL string) oauthConfig {
	if resourceURL == "" || authServerURL == "" {
		return oauthConfig{}
	}
	o := oauthConfig{metaPath: server.ProtectedResourceMetadataPath(resourceURL)}
	o.metaURL = originOf(resourceURL) + o.metaPath
	o.handler = server.NewProtectedResourceMetadataHandler(server.ProtectedResourceMetadataConfig{
		Resource:             resourceURL,
		AuthorizationServers: []string{authServerURL},
	})
	return o
}

func (o oauthConfig) enabled() bool { return o.handler != nil }

func (o oauthConfig) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+o.metaURL+`"`)
	http.Error(w, "authorization required", http.StatusUnauthorized)
}

// refuseToken answers a request whose token the authorization server rejected.
func (o oauthConfig) refuseToken(w http.ResponseWriter) {
	challenge := `Bearer error="invalid_token", error_description="token is invalid or expired"`
	if o.enabled() {
		challenge += `, resource_metadata="` + o.metaURL + `"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	http.Error(w, "token is invalid or expired", http.StatusUnauthorized)
}

func originOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.IsAbs() && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return rawURL
}

// addToolTitles gives every tool without one a human-readable title derived
// from its name ("getWorkspaces" -> "Get workspaces"). Connector directories
// require a title per tool; clients show it instead of the raw name.
func addToolTitles(s *server.MCPServer) {
	for name, st := range s.ListTools() {
		if st.Tool.Title != "" || st.Tool.Annotations.Title != "" {
			continue
		}
		t := st.Tool
		t.Title = humanizeToolName(name)
		t.Annotations.Title = t.Title
		s.AddTool(t, st.Handler)
	}
}

// hostedDescriptions replaces descriptions whose stdio wording sends the
// model to tools or files the hosted server does not have (login,
// set-workspace, pullSmartForm and the local manifest). Connector reviews
// compare each description with what the tool can do.
var hostedDescriptions = map[string]string{
	"getWorkspaces": "List the workspaces you belong to (id + name). Use it to choose a workspace by name without knowing its id.",
	"rollbackFile":  "Restore a Smart Form file to a prior version. Creates a new version whose content equals the target version. Requires actors.management scope.",
}

// hostedOmittedTools are not offered by a hosted connector: the Smart Form
// runtime (appGetPage / appSendForm) runs another app's Corezoid process with
// arbitrary side effects on the caller's behalf. They stay in the local
// server.
var hostedOmittedTools = []string{"appGetPage", "appSendForm"}

// hostedArgRedactions removes text from argument descriptions: the
// corezoidSyncApi options source embeds Corezoid API credentials in a form
// field, which a hosted connector does not ask for.
var hostedArgRedactions = map[string]map[string]string{
	"createForm": {"sections": "|corezoidSyncApi{value.convId,apiLogin,apiSecret}"},
	"updateForm": {"sections": "|corezoidSyncApi{value.convId,apiLogin,apiSecret}"},
}

// hostedAccIDDescription replaces the stdio wording "Defaults to the
// configured workspace if omitted": a hosted connection names a workspace only
// when its URL does (/mcp/workspaces/<id>), so on the bare /mcp route the
// model must pass accId itself.
const hostedAccIDDescription = "Workspace id from getWorkspaces. Required unless the connector URL already names a workspace (/mcp/workspaces/<id>)."

// hostedWorkspaceArgTools are engine tools that take their workspace from
// the connection only; hosted mode declares accId on them so they also run
// on the bare /mcp route (mcpserver's workspaceFromArgs middleware reads it).
var hostedWorkspaceArgTools = map[string]bool{
	"uploadActorPicture": true, "uploadActorPictureBulk": true, "createChart": true, "updateChart": true,
	"exportGraph": true, "importGraph": true, "uploadGraphFile": true, "getTaskStatus": true,
}

// activeWorkspace is stdio wording for the .env workspace; hosted connections
// have no such default.
const (
	activeWorkspace = "the active workspace"
	hostedWorkspace = "the workspace given by accId (or named in the connector URL)"
)

func propsMention(props map[string]any, text string) bool {
	for _, v := range props {
		if p, ok := v.(map[string]any); ok {
			if d, ok := p["description"].(string); ok && strings.Contains(d, text) {
				return true
			}
		}
	}
	return false
}

func applyHostedDescriptions(s *server.MCPServer) {
	for name, st := range s.ListTools() {
		desc, hasDesc := hostedDescriptions[name]
		redactions, hasRedactions := hostedArgRedactions[name]
		_, hasAccID := st.Tool.InputSchema.Properties["accId"]
		if !hasAccID && hostedWorkspaceArgTools[name] {
			// the stateless workspaceFromArgs middleware reads it
			hasAccID = true
		}
		mentionsActive := strings.Contains(st.Tool.Description, activeWorkspace) || propsMention(st.Tool.InputSchema.Properties, activeWorkspace)
		if !hasDesc && !hasRedactions && !hasAccID && !mentionsActive {
			continue
		}
		t := st.Tool
		if hasDesc {
			t.Description = desc
		}
		if hasRedactions {
			props := make(map[string]any, len(t.InputSchema.Properties))
			for k, v := range t.InputSchema.Properties {
				props[k] = v
			}
			for arg, cut := range redactions {
				p, ok := props[arg].(map[string]any)
				if !ok {
					continue
				}
				cp := make(map[string]any, len(p))
				for k, v := range p {
					cp[k] = v
				}
				if d, ok := cp["description"].(string); ok {
					cp["description"] = strings.ReplaceAll(d, cut, "")
				}
				props[arg] = cp
			}
			t.InputSchema.Properties = props
		}
		if mentionsActive {
			t.Description = strings.ReplaceAll(t.Description, "accId defaults to "+activeWorkspace, "accId defaults to the workspace named in the connector URL")
			t.Description = strings.ReplaceAll(t.Description, activeWorkspace, hostedWorkspace)
			props := make(map[string]any, len(t.InputSchema.Properties))
			for k, v := range t.InputSchema.Properties {
				if p, ok := v.(map[string]any); ok {
					if d, ok := p["description"].(string); ok && strings.Contains(d, activeWorkspace) {
						cp := make(map[string]any, len(p))
						for pk, pv := range p {
							cp[pk] = pv
						}
						cp["description"] = strings.ReplaceAll(d, activeWorkspace, hostedWorkspace)
						v = cp
					}
				}
				props[k] = v
			}
			t.InputSchema.Properties = props
		}
		if hasAccID {
			props := make(map[string]any, len(t.InputSchema.Properties))
			for k, v := range t.InputSchema.Properties {
				props[k] = v
			}
			cp := map[string]any{"type": "string"}
			if p, ok := props["accId"].(map[string]any); ok {
				for k, v := range p {
					cp[k] = v
				}
			}
			// An accId that only feeds a convenience lookup is not required:
			// keep its own wording, minus the stdio default.
			if d, _ := cp["description"].(string); strings.HasPrefix(d, tools.OptionalAccIDPrefix) {
				cp["description"] = strings.ReplaceAll(d, "Defaults to the configured workspace if omitted.", "Defaults to the workspace named in the connector URL.")
			} else {
				cp["description"] = hostedAccIDDescription
			}
			props["accId"] = cp
			t.InputSchema.Properties = props
		}
		s.AddTool(t, st.Handler)
	}
}

// humanizeToolName splits camelCase and kebab/snake case into words and
// capitalises the first: "uploadActorPictureBulk" -> "Upload actor picture bulk".
func humanizeToolName(name string) string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	runes := []rune(name)
	for i, r := range runes {
		switch {
		case r == '-' || r == '_' || r == ' ':
			flush()
		case unicode.IsUpper(r) && len(cur) > 0 && (unicode.IsLower(cur[len(cur)-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	if len(words) == 0 {
		return name
	}
	first := []rune(words[0])
	first[0] = unicode.ToUpper(first[0])
	words[0] = string(first)
	return strings.Join(words, " ")
}
