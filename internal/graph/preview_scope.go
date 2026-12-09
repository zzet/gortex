package graph

// PreviewScope bounds a graph preview read at the source. Repos empty means the
// whole corpus. NodeKinds non-empty admits only those node kinds; when empty,
// file nodes are excluded, the preview's default visibility rule. ExcludeRepos
// drops the named repositories from an otherwise unscoped read, so a wide
// selection can be expressed within the request's filter limits.
type PreviewScope struct {
	Repos        []string
	NodeKinds    []string
	ExcludeRepos []string
}
