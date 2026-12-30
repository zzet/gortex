package graphview

// ReasonDeferredToFollowup is the reason a generation records, with the state
// incomplete, for a producer whose data it left behind for the
// post-publication follow-up: incomplete now, completed by a layer above that
// covers the same paths with the follow-up. It is a fixed token so code can
// tell it from a producer that is incomplete for good (a sparse generation's
// similarity); the writer, the debt's derivation and the rider compare it.
const ReasonDeferredToFollowup = "deferred_to_followup"

// ReasonGoTypecheckFailed is the reason of an incomplete graph.semantic row
// whose Go pass ended in a way that running it again would not change. Nothing
// is owed for the paths of such a generation, including what a generation
// below it owed for them. A view reads it as incomplete until layers above
// that finished their pass cover its paths.
const ReasonGoTypecheckFailed = "go_typecheck_failed"

// ReasonContractsPending records external contract work separately from graph
// publication. Only acknowledgment of its exact work tokens clears the debt;
// replacing or deleting a file does not establish completion.
const ReasonContractsPending = "contracts_pending"

// ReasonExtendedConfigMissing is the reason a generation records, with the
// state incomplete, for local resolution and incoming edges when a tsconfig or
// jsconfig it resolved through extends a file its tree does not hold, such as
// a generated config that git ignores. Imports through the aliases that file
// declares are left unresolved. Building the same tree again gives the same
// result, so the generation stays reusable; code tells it from a truncated
// closure, which a new build may complete, by this fixed token.
const ReasonExtendedConfigMissing = "extended_config_missing"

// ReasonDependentsCut is the reason a working-tree delta records, with the
// state incomplete, for local resolution and incoming edges when its cap left
// out unchanged files that use a name the save moved. Their rows stay as the
// layers below have them. A later save can build on such a delta: the view
// over both still reads incomplete, and starting from the commit again would
// cut the same files at every save.
const ReasonDependentsCut = "dependents_cut"
