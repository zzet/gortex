#!/bin/sh
# Logs a macOS runner's memory, swap and paging counters, and the Go build
# parallelism. Diagnostic only: it never fails the job. The Pageouts and
# Swapouts counters count since boot, so compare two probes of one job.
label=${1:-now}
pageouts=$(vm_stat 2>/dev/null | awk '/^Pageouts:/ {gsub(/\./, "", $2); print $2}')
swapouts=$(vm_stat 2>/dev/null | awk '/^Swapouts:/ {gsub(/\./, "", $2); print $2}')
compressions=$(vm_stat 2>/dev/null | awk '/^Compressions:/ {gsub(/\./, "", $2); print $2}')
free=$(memory_pressure 2>/dev/null | awk -F': ' '/free percentage/ {print $2}')
echo "memory $label: pageouts=${pageouts:-?} swapouts=${swapouts:-?} compressions=${compressions:-?} free=${free:-?} swap: $(sysctl -n vm.swapusage 2>/dev/null)"
echo "memory $label: $(sysctl -n hw.memsize 2>/dev/null) bytes, $(sysctl -n hw.ncpu 2>/dev/null) CPUs; GOMAXPROCS=${GOMAXPROCS:-unset} GOFLAGS='$(go env GOFLAGS 2>/dev/null)' (go builds GOMAXPROCS packages at once unless GOFLAGS sets -p)"
top -l 1 -n 0 2>/dev/null | grep -E '^(PhysMem|VM|Swap)' | sed "s/^/memory $label: /"
echo "::group::vm_stat $label"
vm_stat 2>/dev/null
echo "::endgroup::"
exit 0
