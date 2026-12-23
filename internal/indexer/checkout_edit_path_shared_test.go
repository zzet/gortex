package indexer

import "time"

// owedCycleWindowRefusal reports why a committed edit's P is not the window of
// the cycle that owed its ticket, or "" when it is: the timeline holds the
// ticket's enqueue, the cycle's start and the ticket's completion, P names the
// checkout refresh cycle and spans cycle_started..ticket_completed, and the
// cycle did not start before the ticket was enqueued.
//
// The cycle reads the tickets it owes and only then takes its start instant,
// so the start may equal the enqueue: on a clock that advances in ticks (on
// Windows, Go's monotonic reading too), both can read the same tick.
func owedCycleWindowRefusal(snapshot PublicationPhaseSnapshot) string {
	offsets := phaseOffsets(snapshot)
	enqueued, okE := offsets[PublicationTicketEnqueued]
	started, okS := offsets[PublicationCycleStarted]
	completed, okC := offsets[PublicationTicketCompleted]
	window := snapshot.EditTimings().Window
	switch {
	case !okE || !okS || !okC:
		return "the timeline lacks ticket_enqueued, cycle_started or ticket_completed"
	case window.PatchAccounting == nil || window.PatchAccounting.ExecutionDisposition != "checkout_refresh_cycle":
		return "P does not name the checkout refresh cycle"
	case window.PatchWallMS == nil || *window.PatchWallMS != float64(completed-started)/1e6:
		return "P does not span cycle_started..ticket_completed"
	case started < enqueued:
		return "the cycle started before the ticket was enqueued"
	}
	return ""
}

// windowsClockTick is how far a Windows clock advances at its default timer
// resolution (64 Hz).
const windowsClockTick = 15625 * time.Microsecond
