package mcp

import "regexp"

// The cold tools/list is the list a live server sends the same session: the
// compact surface by default, a forwarded preset, and a machine profile's
// preset, with identical schemas.
// coldBudgetSize matches the repository-size clause a live server with a
// graph adds to the exploration budget line (toolBudgetSuffix).
var coldBudgetSize = regexp.MustCompile(`this repo indexes ~[0-9]+ nodes — `)
