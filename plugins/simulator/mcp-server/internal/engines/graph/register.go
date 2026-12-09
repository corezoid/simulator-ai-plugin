package graph

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/engines/ecore"
)

// Register adds all graph engine tools to the MCP server.
func Register(s *server.MCPServer) {
	// The file tools read and write the server's working directory. On a
	// hosted (stateless) server that disk is shared by every caller, so they
	// are not offered there at all.
	if !ecore.IsStateless() {
		registerFileTools(s)
	}
	registerAPITools(s)
}

func registerFileTools(s *server.MCPServer) {
	s.AddTool(
		mcp.NewTool("pullGraphFile",
			mcp.WithDescription("Fetch all actors and edges from a layer and write them to <layerId>.yaml in the current working directory."),
			mcp.WithString("layerId", mcp.Description("Layer actor UUID to pull."), mcp.Required()),
		),
		handlePullGraphFile,
	)

	s.AddTool(
		mcp.NewTool("pushGraphFile",
			mcp.WithDescription("Read <layerId>.yaml from the current working directory and sync it with the server layer: creates missing actors/edges, updates changed ones, removes extras. Updates the file in place with server-assigned UUIDs. An actor id that is a UUID refers to that existing actor: it is placed on the layer (and its title/data updated), not copied — use a local id (e.g. `order1`) to create a new actor. "+
				"Every edge is created as a link AND drawn on the layer (placed with both node laIds). Top-level keys are `layerId`, `actors`, `edges` only; a file with no `edges:` key leaves the layer's edges alone, `edges: []` removes them all. "+
				"Always read `warnings` and `edges.notPlaced` in the result: they report an edge that was linked but could not be drawn, a file with actors and no edges, and unknown keys such as `links:`."),
			mcp.WithString("layerId", mcp.Description("Layer actor UUID — file <layerId>.yaml must exist in the current working directory."), mcp.Required()),
		),
		handlePushGraphFile,
	)
}

func registerAPITools(s *server.MCPServer) {
	s.AddTool(
		mcp.NewTool("getAllLayerPlacements",
			mcp.WithDescription("Return every placement (actorId, laId, formId, title, position) on a layer in one call. Walks the paginated /graph_layers/paginated/{layerId}?type=nodes endpoint internally, so the caller does not need to enumerate formIds."),
			mcp.WithString("layerId", mcp.Description("UUID of the layer to enumerate."), mcp.Required()),
		),
		handleGetAllLayerPlacements,
	)

	s.AddTool(
		mcp.NewTool("compactGraphLayout",
			mcp.WithDescription("Auto-layout: repositions every placement on a layer into a tight domain-clustered grid. Buckets (actors with more incoming edges than bucketThreshold, default 3) become cluster headers; their children are arranged in a grid below; orphan actors stack into a Misc zone. Tunable via clustersPerRow / nodesPerRow / nodeDX / nodeDY."),
			mcp.WithString("layerId", mcp.Description("UUID of the layer to lay out."), mcp.Required()),
			mcp.WithString("strategy", mcp.Description("Layout strategy. Today only `domain-clusters` is implemented.")),
			mcp.WithNumber("bucketThreshold", mcp.Description("Minimum incoming-edge count for an actor to be treated as a bucket. Default 3.")),
			mcp.WithNumber("clustersPerRow", mcp.Description("Number of clusters per super-grid row. Default 4.")),
			mcp.WithNumber("nodesPerRow", mcp.Description("Number of children per row inside a cluster. Default 4.")),
			mcp.WithNumber("nodeDX", mcp.Description("Horizontal spacing between nodes, px. Default 130.")),
			mcp.WithNumber("nodeDY", mcp.Description("Vertical spacing between nodes, px. Default 95.")),
		),
		handleCompactGraphLayout,
	)

	s.AddTool(
		mcp.NewTool("pruneLongEdges",
			mcp.WithDescription("Delete edges whose Manhattan distance between endpoints exceeds maxDistancePx (default 600). By default preserveParentEdges:true keeps edges where either endpoint is a hierarchy bucket. Use dryRun:true to preview. Returns scanned/deleted/kept_short/kept_parent counts plus up to 10 example deletions."),
			mcp.WithString("layerId", mcp.Description("UUID of the layer."), mcp.Required()),
			mcp.WithNumber("maxDistancePx", mcp.Description("Distance threshold in pixels (Manhattan). Default 600.")),
			mcp.WithNumber("bucketThreshold", mcp.Description("Min incoming-edge count for an actor to count as a hierarchy bucket. Default 3.")),
			mcp.WithBoolean("preserveParentEdges", mcp.Description("Keep long edges where either endpoint is a bucket. Default true.")),
			mcp.WithBoolean("dryRun", mcp.Description("Don't delete; just count what would be deleted. Default false.")),
		),
		handlePruneLongEdges,
	)

	// A hosted (stateless) server has no files of its own to offer: the
	// handlers refuse localPath there, and the schema does not offer it.
	pictureSources, sourceList := "an HTTP URL, a local path, or a raw base64 string", "imageUrl / localPath / base64"
	if ecore.IsStateless() {
		pictureSources, sourceList = "a public HTTPS URL or a raw base64 string", "imageUrl / base64"
	}
	pictureOpts := []mcp.ToolOption{
		mcp.WithDescription("Upload an image and set it as the actor's picture (graph node avatar). Source can be " + pictureSources + ". SVG sources are auto-rasterised to PNG."),
		mcp.WithString("actorId", mcp.Description("Actor UUID whose picture should be set."), mcp.Required()),
		mcp.WithNumber("formId", mcp.Description("Form ID the actor belongs to (needed for the updateActor endpoint)."), mcp.Required()),
		mcp.WithString("imageUrl", mcp.Description("Public HTTP(S) URL of the image. One of "+sourceList+" is required.")),
	}
	if !ecore.IsStateless() {
		pictureOpts = append(pictureOpts, mcp.WithString("localPath", mcp.Description("Absolute path to an image file on the MCP server host. One of "+sourceList+" is required.")))
	}
	pictureOpts = append(pictureOpts,
		mcp.WithString("base64", mcp.Description("Raw base64-encoded image bytes (optionally with a data: prefix). One of "+sourceList+" is required.")),
		mcp.WithString("filename", mcp.Description("Override the upload filename (extension drives Content-Type).")),
		mcp.WithNumber("pngWidth", mcp.Description("PNG width when the source is SVG and gets auto-rasterised. Default 256.")),
		mcp.WithNumber("pngHeight", mcp.Description("PNG height when the source is SVG and gets auto-rasterised. Default 256.")),
		mcp.WithString("svgFillColor", mcp.Description("Optional brand colour injected on the <svg> root before rasterising.")),
	)
	s.AddTool(mcp.NewTool("uploadActorPicture", pictureOpts...), handleUploadActorPicture)

	s.AddTool(
		mcp.NewTool("uploadActorPictureBulk",
			mcp.WithDescription("Set pictures on many actors in one call. Identical source images are uploaded once and reused (SHA-256 dedup). Each item supports "+sourceList+" / picture plus optional filename, pngWidth, pngHeight, svgFillColor."),
			mcp.WithArray("items", mcp.Description("Array of {actorId, formId, ["+strings.ReplaceAll(sourceList, " / ", "|")+"|picture], filename?, pngWidth?, pngHeight?, svgFillColor?}. Max 500 per call."), mcp.Required()),
			mcp.WithNumber("pngWidth", mcp.Description("Default PNG width for SVG auto-rasterisation. Per-item value wins. Default 256.")),
			mcp.WithNumber("pngHeight", mcp.Description("Default PNG height for SVG auto-rasterisation. Per-item value wins. Default 256.")),
			mcp.WithString("svgFillColor", mcp.Description("Default brand colour to inject on the <svg> root. Per-item value wins.")),
		),
		handleUploadActorPictureBulk,
	)

	s.AddTool(
		mcp.NewTool("createChart",
			mcp.WithDescription("Create a Dashboard (chart) actor on a graph layer. Two source modes: actorFilter (default — charts top-N actors from a form filtered by accountName+currency) or direct accounts (an explicit list). The chart inherits accounts from the layer and, if the layer is already linked to a Graphs actor, from that graph — link the layer to its graph BEFORE calling. Returns {dashboardActorId, filterActorId, laId, warnings?}."),
			mcp.WithString("layerId", mcp.Description("Layer actor UUID where the chart will be placed."), mcp.Required()),
			mcp.WithString("title", mcp.Description("Chart title shown on the dashboard actor."), mcp.Required()),
			mcp.WithString("description", mcp.Description("Optional description for the chart.")),
			mcp.WithString("chartType", mcp.Enum(chartTypes...), mcp.Description("Chart visual type. Default line.")),
			mcp.WithString("counterType", mcp.Enum(chartCounterTypes...), mcp.Description("\"Show values as\": amount (default) = account amount per interval; count = number of transactions per interval. Per series, incomeType picks the side: count + credit = incoming transactions per interval; amount + total = credit − debit per interval.")),
			mcp.WithString("range", mcp.Enum(chartRanges...), mcp.Description("Time range. Default lastHour. line/stackedBar cannot use allTime; realTime and lineRealTime are swapped to match the chartType.")),
			mcp.WithString("orderValue", mcp.Enum(chartOrderValues...), mcp.Description("Sort values: default (as returned), desc, asc. Ignored for line and stackedBar — the UI always stores default for them.")),
			mcp.WithNumber("positionX", mcp.Description("X position on the layer canvas. Default 0.")),
			mcp.WithNumber("positionY", mcp.Description("Y position on the layer canvas. Default 0.")),
			mcp.WithString("filterActorId", mcp.Description("(actorFilter mode) UUID of an existing ActorFilters actor to reuse.")),
			mcp.WithString("filterTitle", mcp.Description("(actorFilter mode) Title for a newly created ActorFilters actor. Defaults to the chart title.")),
			mcp.WithNumber("sourceFormId", mcp.Description("(actorFilter mode) Numeric form ID whose actors will be charted. Required when filterActorId is not provided.")),
			mcp.WithString("accountNameId", mcp.Description("(actorFilter mode) UUID of the account name to chart. Required when filterActorId is not provided.")),
			mcp.WithNumber("currencyId", mcp.Description("(actorFilter mode) Numeric currency ID. Required when filterActorId is not provided.")),
			mcp.WithNumber("top", mcp.Description("(actorFilter mode) Number of top actors to show. Default 20.")),
			mcp.WithArray("accounts", mcp.Description("(direct accounts mode) Explicit series: each {actorId, currencyId, nameId, color?, incomeType? (total (default) | credit | debit)}; actorId, nameId and a positive currencyId are required, and no two items may share actorId+nameId+currencyId+incomeType (the chart would show them once). When provided, actorFilter params are ignored.")),
		),
		handleCreateChart,
	)

	s.AddTool(
		mcp.NewTool("updateChart",
			mcp.WithDescription("Reconfigure an existing Dashboard (chart) actor in place — same actor id, same layer, same account inheritance. Pass only what changes; everything else keeps its current value, and the result is validated exactly like createChart. Changes the chart type, time range, counterType, orderValue (sort), incomeType, top, the actorFilter source (filterActorId, or sourceFormId/accountNameId/currencyId — which builds a new ActorFilters actor) or the direct-accounts series (accounts). With laId + layerId it also re-places the chart with chart layerSettings (expand, width/height): /papi cannot edit a placement in place, so it gets a new laId at the same position (anything keyed by the old laId, such as its star, is not carried over), and it is refused if layer edges are drawn to it. Use this instead of updateActor, which blocks hand-written data.source. Returns {dashboardActorId, sourceType, chartType, counterType, range, orderValue, filterActorId?, laId?, previousLaId?, warnings?}."),
			mcp.WithString("dashboardActorId", mcp.Description("UUID of the Dashboards (chart) actor to reconfigure."), mcp.Required()),
			mcp.WithString("chartType", mcp.Enum(chartTypes...), mcp.Description("New chart visual type.")),
			mcp.WithString("counterType", mcp.Enum(chartCounterTypes...), mcp.Description("\"Show values as\": amount = account amount per interval; count = number of transactions per interval.")),
			mcp.WithString("range", mcp.Enum(chartRanges...), mcp.Description("New time range. line/stackedBar cannot use allTime; realTime and lineRealTime are swapped to match the chartType.")),
			mcp.WithString("orderValue", mcp.Enum(chartOrderValues...), mcp.Description("Sort values: default (as returned), desc, asc. Ignored for line and stackedBar — the UI always stores default for them.")),
			mcp.WithString("incomeType", mcp.Enum(chartIncomeTypes...), mcp.Description("(direct accounts mode) Side of every series: total = credit − debit, credit = incoming, debit = outgoing. With accounts, it fills each series that names none.")),
			mcp.WithNumber("top", mcp.Description("(actorFilter mode) Number of top actors to show. Refused on a chart that groups its actors by fields (UI display mode \"group by\").")),
			mcp.WithString("filterActorId", mcp.Description("(actorFilter mode) Repoint the chart at this existing ActorFilters actor (switches a direct-accounts chart to actorFilter mode).")),
			mcp.WithString("filterTitle", mcp.Description("(actorFilter mode) Title of the new ActorFilters actor, or the dynamic source's title when the filter is kept.")),
			mcp.WithNumber("sourceFormId", mcp.Description("(actorFilter mode) Form whose actors are charted. Any of sourceFormId/accountNameId/currencyId creates a new ActorFilters actor (a filter can back several charts, so it is never edited); the ones not passed come from the current filter.")),
			mcp.WithString("accountNameId", mcp.Description("(actorFilter mode) UUID of the account name to chart.")),
			mcp.WithNumber("currencyId", mcp.Description("(actorFilter mode) Numeric currency ID.")),
			mcp.WithArray("accounts", mcp.Description("(direct accounts mode) Replaces every series and switches the chart to direct-accounts mode: each {actorId, currencyId, nameId, color?, incomeType? (total | credit | debit)}; actorId, nameId and a positive currencyId are required, and no two items may share actorId+nameId+currencyId+incomeType. Cannot be combined with the actorFilter params.")),
			mcp.WithString("layerId", mcp.Description("Layer UUID the laId placement is on. Required with laId.")),
			mcp.WithNumber("laId", mcp.Description("The chart's placement on layerId (from createChart or getAllLayerPlacements). Re-places it as an expanded chart with the layer settings below — the result's laId is the new placement.")),
			mcp.WithBoolean("expand", mcp.Description("Show the placement as an expanded chart (true, default) or as a collapsed node (false). Needs laId.")),
			mcp.WithNumber("width", mcp.Description("Expanded chart width in px, at least 650 (the UI default). Pass with height. Needs laId.")),
			mcp.WithNumber("height", mcp.Description("Expanded chart height in px, at least 450 (the UI default). Pass with width. Needs laId.")),
		),
		handleUpdateChart,
	)

	// ---- Async import/export tasks (backed by pong-server task API) ----
	//
	// Export flow:  exportGraph → poll getTaskStatus → completed details contain
	//               file.fileName which can be passed to importGraph.
	// Import flow:  uploadGraphFile (if importing an external file) → get
	//               fileName → importGraph(fileName) → poll getTaskStatus.

	s.AddTool(
		mcp.NewTool("exportGraph",
			mcp.WithDescription("Export selected actors (by UUID, form, or entire workspace) to a .graph archive file visible in the workspace Exports section. Before calling: 1) ask the user whether to export the entire workspace (allWorkspace:true) or a specific graph — if specific, use searchActors or getForms to find actor/form IDs; 2) ask which data to include: attachments, transactions, processes, users, balances (show defaults so the user can confirm or change). Operation is async — poll getTaskStatus until status is \"completed\"; completed details include file.fileName (pass to importGraph to re-import). Provide at least one filter: actors, forms, or allWorkspace."),
			mcp.WithArray("actors", mcp.Description("List of actor UUIDs to export.")),
			mcp.WithArray("forms", mcp.Description("List of numeric form IDs — all actors in these forms are exported.")),
			mcp.WithBoolean("allWorkspace", mcp.Description("Export every actor in the workspace. Default false.")),
			mcp.WithBoolean("attachments", mcp.Description("Include attachment files and pictures. Default true.")),
			mcp.WithBoolean("transactions", mcp.Description("Include account transactions and transfers. Default false.")),
			mcp.WithBoolean("processes", mcp.Description("Include Corezoid processes and API Gateway configs. Default false.")),
			mcp.WithBoolean("users", mcp.Description("Include user access rules and permissions. Default false.")),
			mcp.WithBoolean("balances", mcp.Description("Include account balances. Default false.")),
			mcp.WithBoolean("connectorsToAccounts", mcp.Description("Include account connectors/integrations. Default true.")),
			mcp.WithBoolean("accountToActors", mcp.Description("Include account-to-actor mappings. Default true.")),
			mcp.WithBoolean("systemCounters", mcp.Description("Include system counter accounts. Default false.")),
			mcp.WithNumber("maxRecursionLevel", mcp.Description("Max depth when traversing actor relationships. 0 = unlimited (default).")),
		),
		handleExportGraph,
	)

	s.AddTool(
		mcp.NewTool("uploadGraphFile",
			mcp.WithDescription("Upload a .graph archive to workspace storage and return the storage fileName for use with importGraph. Accepts base64-encoded content or a public URL. Not needed when re-importing a file exported in the same workspace — pass details.file.fileName from the completed exportGraph task directly to importGraph."),
			mcp.WithString("base64", mcp.Description("Base64-encoded .graph file content (optionally with data: URI prefix). One of base64 or fileUrl is required.")),
			mcp.WithString("fileUrl", mcp.Description("Public URL to download the .graph file from. One of base64 or fileUrl is required.")),
			mcp.WithString("originalName", mcp.Description("Original filename (e.g. \"backup.graph\"). Default \"import.graph\".")),
		),
		handleUploadGraphFile,
	)

	s.AddTool(
		mcp.NewTool("importGraph",
			mcp.WithDescription("Import a .graph archive into the workspace, restoring actors, forms, edges, and related data. Before calling: 1) determine the file source — if re-importing from a previous export, use details.file.fileName from getTaskStatus; if importing an external file, ask the user for a URL and upload it first with uploadGraphFile to get the fileName; 2) ask the user about reference strategies — for each entity type (actors, forms, transfers, transactions, processes) choose \"reuse\" (merge with existing data) or \"replace\" (create new copies), show defaults and let the user confirm or change; 3) ask if user permission remapping is needed. Operation is async — poll getTaskStatus until done."),
			mcp.WithString("fileName", mcp.Description("Storage fileName of the .graph file (from exportGraph details or uploadGraphFile result)."), mcp.Required()),
			mcp.WithArray("users", mcp.Description("User ID remapping array. Each element: {fromId (number), toIds (number array)}.")),
			mcp.WithString("actorRefStrategy", mcp.Description("Actor reference strategy: \"reuse\" (merge with existing) or \"replace\" (create new). Empty = server default.")),
			mcp.WithString("actorRefReplacePrefix", mcp.Description("Prefix for actor references when strategy is \"replace\". Auto-generated if empty.")),
			mcp.WithString("formRefStrategy", mcp.Description("Form reference strategy: \"reuse\" or \"replace\".")),
			mcp.WithString("formRefReplacePrefix", mcp.Description("Prefix for form references when strategy is \"replace\". Auto-generated if empty.")),
			mcp.WithString("transferRefStrategy", mcp.Description("Transfer reference strategy: \"reuse\" or \"replace\".")),
			mcp.WithString("transferRefReplacePrefix", mcp.Description("Prefix for transfer references when strategy is \"replace\". Auto-generated if empty.")),
			mcp.WithString("transactionRefStrategy", mcp.Description("Transaction reference strategy: \"reuse\" or \"replace\".")),
			mcp.WithString("transactionRefReplacePrefix", mcp.Description("Prefix for transaction references when strategy is \"replace\". Auto-generated if empty.")),
			mcp.WithString("processesRefStrategy", mcp.Description("Corezoid processes reference strategy: \"reuse\" (merge) or \"replace\" (reimport).")),
			mcp.WithArray("dataReplace", mcp.Description("Data replacement rules. Each element: {from: {type, ref?, id?}, to: {title?, description?, ref?}}.")),
		),
		handleImportGraph,
	)

	s.AddTool(
		mcp.NewTool("getTaskStatus",
			mcp.WithDescription("Poll the status of an export or import task. Returns status (created, started, completed, failed, canceled) and structured details. Call repeatedly every 2-3 seconds until terminal status. For completed exports, the response includes downloadUrl (ready to share with the user) and details.file.fileName (the same file, usable with readAttachment or passed to importGraph for re-import)."),
			mcp.WithNumber("taskId", mcp.Description("Numeric task ID returned by exportGraph or importGraph."), mcp.Required()),
			mcp.WithString("name", mcp.Description("Task type: \"import\" or \"export\"."), mcp.Required()),
		),
		handleGetTaskStatus,
	)
}
