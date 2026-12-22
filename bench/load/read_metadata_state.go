package main

import "encoding/json"

const partialPendingMetadata = "partial_pending"

func metadataObservationTool(tool string) bool {
	return tool == "read.summary" || tool == "read.editing_context"
}

// What one declared successful JSON body says explicitly about its metadata.
type readMetadataObservation struct {
	state string // partialPendingMetadata, or "" when unobserved
	// A get_file_summary answer whose node list is present and empty: the
	// store-busy answer that is useless to the agent that just edited.
	emptySummary bool
}

// This observes only explicit fields in the one declared successful JSON body.
// Missing/unparseable/other-format data is UNOBSERVED, never complete metadata
// and never an empty summary. The existing strict ordered-note decoder
// supplies the same payload boundary.
func observeReadMetadata(r request, args map[string]any, role string, raw json.RawMessage) readMetadataObservation {
	if role != "workload" || r.Tool != "read" || args["operation"] != r.Operation || !metadataObservationTool(r.name()) {
		return readMetadataObservation{}
	}
	payload, err := editOutputPayload(raw, false)
	if err != nil {
		return readMetadataObservation{}
	}
	var body struct {
		Freshness *struct {
			Complete *bool  `json:"complete"`
			State    string `json:"graph_freshness"`
		} `json:"freshness"`
		Nodes json.RawMessage `json:"nodes"` // a JSON null stays "null", absence stays empty
	}
	if json.Unmarshal(payload, &body) != nil {
		return readMetadataObservation{}
	}
	var out readMetadataObservation
	if body.Freshness != nil && body.Freshness.Complete != nil && !*body.Freshness.Complete && body.Freshness.State == "pending" {
		out.state = partialPendingMetadata
	}
	if r.name() == "read.summary" && len(body.Nodes) > 0 {
		var nodes []json.RawMessage
		out.emptySummary = json.Unmarshal(body.Nodes, &nodes) == nil && len(nodes) == 0
	}
	return out
}
