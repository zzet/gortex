package mcp

// analyzeOption is one option of an analyze kind, as capabilities publishes it.
type analyzeOption struct {
	name, jsonType, description string
}

func strOption(name, description string) analyzeOption {
	return analyzeOption{name, "string", description}
}

func numOption(name, description string) analyzeOption {
	return analyzeOption{name, "number", description}
}

func boolOption(name, description string) analyzeOption {
	return analyzeOption{name, "boolean", description}
}

func (o analyzeOption) schema() map[string]any {
	return map[string]any{"type": o.jsonType, "description": o.description}
}

const (
	analyzePathPrefixBlurb = "Scope to files under this path prefix, e.g. 'internal/auth/'"
	analyzeKindsBlurb      = "Comma-separated symbol kinds; default function,method. Pass 'all' for every eligible kind"
	analyzeNodeKindsBlurb  = "Comma-separated node kinds to include"
	analyzeLanguagesBlurb  = "Comma-separated languages to keep"
	analyzeDetectorsBlurb  = "Comma-separated detector names to keep"
	analyzeSeverityBlurb   = "Comma-separated severities to keep: error, warning, info"
	analyzeTestsBlurb      = "Override each detector's own default for dropping matches in tests"
	analyzeCWEBlurb        = "Comma-separated CWE identifiers to keep, e.g. 'CWE-78,CWE-89'"
	analyzeTagsBlurb       = "Comma-separated detector tags to keep"
	analyzeKindsOnlyBlurb  = "Return only the per-detector and per-CWE counts, without the matches"
	analyzeRows20Blurb     = "Maximum rows; default 20"
	analyzeRows50Blurb     = "Maximum rows; default 50"
	analyzeRows100Blurb    = "Maximum rows; default 100"
	analyzeRows200Blurb    = "Maximum rows; default 200"
)

// analyzeSharedOption is read by the dispatcher for every kind, but the analyze
// tool does not declare it.
var analyzeSharedOption = strOption("ref", "Narrow to repositories with this reference tag")

// analyzeKindOptions lists the options a kind reads that the analyze tool's own
// schema does not attribute to it: either the schema omits the option, or its
// description names only other kinds. The rest come from those descriptions
// (see analyzeFieldApplies). They live here because the tool schema is sent with
// every tools/list, while this table is only published by capabilities.
//
// TestAnalyzeKindOptionsMatchHandlers derives the same sets from the handlers.
var analyzeKindOptions = map[string][]analyzeOption{
	"annotation_users": {
		strOption("id", "Annotation node ID; returns one row per annotated symbol"),
		strOption("name", "Annotation name, matched exactly and case-insensitively"),
	},
	"bottlenecks": {
		strOption("kinds", analyzeKindsBlurb),
		numOption("limit", analyzeRows50Blurb),
		numOption("min_score", "Drop rows whose risk score is below this; default 1"),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"channel_ops": {strOption("path_prefix", analyzePathPrefixBlurb)},
	"clusters": {
		numOption("limit", analyzeRows50Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"components": {
		strOption("id", "Component symbol ID; returns the children it renders"),
		strOption("name", "Substring of the component name (ignored when id is set)"),
	},
	"concepts": {
		numOption("limit", "Maximum rows; default 30"),
		numOption("min_size", "Drop concepts with fewer members than this; default 3"),
		boolOption("use_llm", "Name the concepts with the configured LLM"),
	},
	"config_readers": {
		numOption("limit", analyzeRows20Blurb),
		strOption("name", "Config key, matched exactly and case-insensitively"),
	},
	"connectivity_health": {numOption("limit", "Maximum files in the dead-weight ranking; default 50")},
	"constructors_missing_fields": {
		numOption("limit", analyzeRows100Blurb),
		numOption("min_missing", "Report only constructors leaving at least this many fields unset; default 1"),
		strOption("path_prefix", analyzePathPrefixBlurb),
		strOption("type_id", "Symbol ID of the one struct or class to check"),
	},
	"coverage_gaps": {strOption("kinds", analyzeKindsBlurb)},
	"coverage_summary": {
		strOption("kinds", analyzeKindsBlurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"cross_repo": {strOption("path_prefix", analyzePathPrefixBlurb)},
	"dbt_models": {
		strOption("name", "Substring of the model or source name"),
		strOption("type", "Resource type: model, seed, snapshot, or source"),
	},
	"dead_code":     {numOption("limit", analyzeRows200Blurb)},
	"def_use":       {strOption("ids", "Comma-separated function or method symbol IDs")},
	"doc_staleness": {numOption("limit", analyzeRows50Blurb)},
	"domain":        analyzeRulepackOptions("cwe", "detector", "exclude_tests", "kinds_only", "language", "limit", "path_prefix", "severity", "tag"),
	"drupal_hooks":  {strOption("name", "Exact hook name, e.g. 'hook_node_insert'")},
	"edge_audit":    {numOption("limit", "Maximum sample rows per section; default 10")},
	"env_var_users": {
		numOption("limit", analyzeRows20Blurb),
		strOption("name", "Variable name, matched exactly and case-insensitively"),
	},
	"error_surface": {strOption("path_prefix", analyzePathPrefixBlurb)},
	"event_emitters": {
		strOption("level", "Log level: error, warn, info, debug, trace, or fatal"),
		strOption("name", "Event name, matched exactly and case-insensitively"),
	},
	"external_calls": {
		strOption("id", "Module node ID; returns one row per external symbol of that module"),
		strOption("module_kind", "Module class: stdlib or module_cache"),
		strOption("module_path", "Substring of the module path"),
		strOption("name", "Substring of the external symbol name (used with id)"),
	},
	"field_writers": {
		strOption("id", "Field symbol ID; reports only that field"),
		numOption("limit", analyzeRows20Blurb),
	},
	"fixes_history": {
		numOption("limit", analyzeRows20Blurb),
		numOption("max_commits", "Commits of history to scan; default 2000"),
	},
	"health_score": {
		strOption("kinds", analyzeKindsBlurb),
		numOption("limit", analyzeRows200Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"hotspots": {
		strOption("direction", "For mode=directional: adds (default) ranks recent additions first, stable ranks old ones first"),
		numOption("limit", analyzeRows20Blurb),
		strOption("mode", "Ranking: complexity (default), novelty, or directional"),
		numOption("window_days", "Look-back window for the novelty and directional modes; default 30"),
	},
	"hygiene": analyzeRulepackOptions("cwe", "kinds_only", "limit", "path_prefix", "tag"),
	"images": {
		strOption("role", "Image role: base or stage"),
		strOption("tag", "Exact image tag"),
	},
	"impact": {
		strOption("kinds", "Comma-separated symbol kinds; default function,method, or every eligible kind when a target is set"),
		numOption("limit", analyzeRows100Blurb),
		numOption("max_score", "Drop rows whose impact score is above this (0..100)"),
		numOption("min_score", "Drop rows whose impact score is below this (0..100)"),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"indirect_mutations": {
		strOption("id", "Field symbol ID; reports only that field"),
		numOption("limit", analyzeRows20Blurb),
	},
	"k8s_resources": {
		strOption("k8s_kind", "Kubernetes kind, e.g. Deployment or Service"),
		strOption("name", "Substring of the resource name"),
		strOption("namespace", "Substring of the namespace"),
	},
	"kcore": {
		numOption("limit", analyzeRows20Blurb),
		numOption("min_degree", "Drop symbols whose core degree is below this"),
		strOption("node_kinds", analyzeNodeKindsBlurb),
	},
	"kustomize": {strOption("dir", "Substring of the overlay directory")},
	"log_events": {
		strOption("level", "Log level: error, warn, info, debug, trace, or fatal"),
		strOption("value", "Substring of the logged literal"),
	},
	"louvain": {numOption("limit", analyzeRows50Blurb)},
	"models": {
		strOption("model", "Substring of the model class name"),
		strOption("orm", "ORM: gorm, sqlalchemy, django, activerecord, jpa, typeorm, ecto, or efcore"),
		strOption("table", "Substring of the table name"),
	},
	"named": analyzeRulepackOptions("exclude_tests", "language", "limit", "path_prefix", "severity"),
	"pagerank": {
		numOption("damping", "Damping factor between 0 and 1"),
		numOption("limit", analyzeRows20Blurb),
		numOption("max_iterations", "Maximum power iterations"),
		strOption("node_kinds", analyzeNodeKindsBlurb),
		numOption("tolerance", "Convergence tolerance"),
	},
	"pubsub": {
		strOption("name", "Topic name, matched exactly and case-insensitively"),
		strOption("role", "Keep topics that have this side: publish or subscribe"),
		strOption("transport", "Transport: nats, kafka, rabbitmq, redis, socketio, eventemitter, or unknown"),
	},
	"race_writes": {
		numOption("limit", analyzeRows50Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"ref_facts": {
		strOption("id", "File path whose references to report; same as path, and wins over it"),
		numOption("limit", analyzeRows200Blurb),
		strOption("path", "File path whose references to report"),
	},
	"resolution_outcomes": {
		numOption("limit", analyzeRows50Blurb),
		strOption("reason", "One outcome: ambiguous_multi_match, candidate_out_of_scope, cross_language_only, stub_only, no_definition, or stdlib_header"),
	},
	"retrieval_log": {
		boolOption("include_recent", "Attach the newest log rows"),
		numOption("limit", "Newest log records to read; default 5000, maximum 200000"),
		strOption("since", "Drop records older than this RFC 3339 timestamp"),
		strOption("tool", "Keep one tool's records"),
		numOption("top", "Distinct zero-result questions to return; default 20"),
		boolOption("zero_only", "Keep only calls that returned nothing"),
	},
	"review": analyzeRulepackOptions("cwe", "detector", "exclude_tests", "kinds_only", "language", "limit", "path_prefix", "severity", "tag"),
	"role": {
		numOption("limit", analyzeRows200Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
		strOption("role", "Architectural role: dead, entry, leaf, adapter, utility, or core"),
	},
	"routes": {
		strOption("method", "HTTP verb or gRPC method"),
		strOption("path", "Substring of the route path, topic, or channel"),
		strOption("type", "Contract type: http, grpc, graphql, topic, or ws"),
	},
	"sast": analyzeRulepackOptions("limit", "path_prefix", "tag"),
	"scc": {
		numOption("limit", "Maximum components; default 50"),
		numOption("member_limit", "Maximum members listed per component; default 100"),
		numOption("min_size", "Drop components with fewer members than this"),
	},
	"sql_call_sites": {
		numOption("limit", analyzeRows20Blurb),
		strOption("name", "Calling symbol name, matched exactly and case-insensitively"),
	},
	"stale_flags": {numOption("older_than", "Flags whose callers were all last touched more than this many days ago; default 365")},
	"string_emitters": {
		strOption("context", "String domain: metric, error_msg, or route"),
		strOption("name", "Substring of the string value"),
	},
	"suggest_boundaries": {
		numOption("limit", "Maximum communities to turn into layers; default 12"),
		numOption("min_size", "Drop communities with fewer members than this; default 3"),
	},
	"swiftui_views": {strOption("role", "Classified role: component or app_entry")},
	"synthesizers":  {strOption("name", "Name of the one synthesizer to report")},
	"tests_as_edges": {
		numOption("limit", analyzeRows200Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"uikit_classes": {strOption("role", "Classified role: view_controller, view, or cell")},
	"unclosed_channels": {
		numOption("limit", analyzeRows50Blurb),
		strOption("path_prefix", analyzePathPrefixBlurb),
	},
	"unsafe_patterns": {strOption("path_prefix", analyzePathPrefixBlurb)},
	"wcc": {
		numOption("limit", "Maximum components; default 50"),
		numOption("member_limit", "Maximum members listed per component; default 100"),
		numOption("min_size", "Drop components with fewer members than this"),
	},
}

// analyzeRulepackOptions picks from the filters the detector-based kinds share.
func analyzeRulepackOptions(names ...string) []analyzeOption {
	all := map[string]analyzeOption{
		"cwe":           strOption("cwe", analyzeCWEBlurb),
		"detector":      strOption("detector", analyzeDetectorsBlurb),
		"exclude_tests": boolOption("exclude_tests", analyzeTestsBlurb),
		"kinds_only":    boolOption("kinds_only", analyzeKindsOnlyBlurb),
		"language":      strOption("language", analyzeLanguagesBlurb),
		"limit":         numOption("limit", analyzeRows200Blurb),
		"path_prefix":   strOption("path_prefix", analyzePathPrefixBlurb),
		"severity":      strOption("severity", analyzeSeverityBlurb),
		"tag":           strOption("tag", analyzeTagsBlurb),
	}
	options := make([]analyzeOption, 0, len(names))
	for _, name := range names {
		options = append(options, all[name])
	}
	return options
}

// analyzeKindProperties returns the options one analyze kind reads, given the
// properties the analyze tool declares.
func analyzeKindProperties(kind string, declared map[string]any) map[string]any {
	properties := make(map[string]any)
	if kind == "help" {
		return properties
	}
	for field, property := range declared {
		// kind selects the handler; target is a request-level selector.
		if field != "kind" && field != "target" && analyzeFieldApplies(kind, property) {
			properties[field] = property
		}
	}
	properties[analyzeSharedOption.name] = analyzeSharedOption.schema()
	if kind == "images" {
		properties["ref"] = strOption("ref", "Substring of the image reference, e.g. 'ghcr.io/acme'").schema()
	}
	for _, option := range analyzeKindOptions[kind] {
		properties[option.name] = option.schema()
	}
	return properties
}
