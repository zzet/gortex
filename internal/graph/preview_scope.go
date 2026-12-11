package graph

import "errors"

// ErrPreviewPreempted reports that a bounded graph preview build yielded to
// store maintenance (such as a WAL reclaim asking older readers to leave) while
// the caller's context was still live.
var ErrPreviewPreempted = errors.New("graph preview yielded to store maintenance")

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
