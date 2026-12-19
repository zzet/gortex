package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestEditProbeDelayedObservationUsesActualReplyNotObserverOrder(t *testing.T) {
	for _, beforeEdit := range []bool{false, true} {
		t.Run(map[bool]string{false: "after_edit", true: "before_edit"}[beforeEdit], func(t *testing.T) {
			corpus := editProbeCorpus()
			plan, err := makeEditProbePlan(corpus, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			step := plan.Steps[0]
			sink := newEditProbeHeldSink(t)
			sink.unblock()
			state := startHeldEditProbeSpool(t, sink)
			state.step = step
			state.record = newEditProbeRecord(corpus, step)
			state.record.Errors = nil
			origin := time.Now()
			state.started = origin.Add(10 * time.Millisecond)
			run := &editProbeRuntime{origin: origin, plan: plan, p: &privateRun{Repos: []privateRepo{{Corpus: corpus}}}}
			body, err := json.Marshal(map[string]any{"name": step.Marker, "source": strings.ReplaceAll(corpus.EditTemplate, "{{marker}}", step.Marker)})
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(body)}}})
			if err != nil {
				t.Fatal(err)
			}
			finished := origin.Add(15 * time.Millisecond)
			if beforeEdit {
				finished = origin.Add(5 * time.Millisecond)
			}
			identity := wireCallIdentity{WriteStarted: origin.Add(time.Millisecond), Finished: finished}
			if err := run.observeProbe(state, editProbeOracle{name: "source"}, origin, wire, identity, nil, false); err != nil {
				t.Fatal(err)
			}
			first := state.record.FirstCorrect["source"]
			if beforeEdit {
				if first.Value != nil || len(state.record.Errors) != 1 {
					t.Fatalf("late observer hid pre-edit reply: first%+v errors%v", first, state.record.Errors)
				}
			} else {
				if first.Value == nil || *first.Value != 5 {
					t.Fatalf("observer timing replaced actual reply: %+v", first)
				}
				identity.Finished = origin.Add(20 * time.Millisecond)
				if err := run.observeProbe(state, editProbeOracle{name: "source"}, origin, wire, identity, nil, false); err != nil {
					t.Fatal(err)
				}
				if *state.record.FirstCorrect["source"].Value != 5 {
					t.Fatal("later paired probe replaced first success")
				}
			}
		})
	}
}

func TestDeleteProbeRequiresPostSendRead(t *testing.T) {
	c := editProbeRenameCorpus(t, "go", 1)
	c.EditKind = "delete"
	plan, err := makeEditProbePlan(c, 42, 1)
	if err != nil {
		t.Fatal(err)
	}
	step := plan.Steps[0]
	origin := time.Now()
	r := &editProbeRuntime{origin: origin, plan: plan, p: &privateRun{Repos: []privateRepo{{Corpus: c}}}}
	state := &editProbeState{step: step, record: newEditProbeRecord(c, step), started: origin.Add(time.Millisecond)}
	state.record.Errors = nil
	oracle := editProbeOracle{name: "text", call: request{Tool: "search", Operation: "text"}}
	data, err := json.Marshal(stubContent(map[string]any{"query": step.Marker + "Before", "count": 0, "matches": []any{}}))
	if err != nil {
		t.Fatal(err)
	}
	observe := func(sent, finished time.Time) {
		t.Helper()
		identity := wireCallIdentity{WriteStarted: sent, Finished: finished}
		row, err := r.observeProbeRow(state, oracle, origin.Add(4*time.Millisecond), data, identity, nil, false)
		if err != nil || row["correct"] != true {
			t.Fatalf("absence evidence lost: row=%v err=%v", row, err)
		}
	}
	observe(origin, origin)
	if len(state.record.Errors) != 1 || state.record.Errors[0] != "marker visible before its own edit" {
		t.Fatal("absence before the edit was not reported")
	}
	observe(origin.Add(2*time.Millisecond), origin.Add(2*time.Millisecond))
	state.editWrite = origin.Add(3 * time.Millisecond)
	observe(time.Time{}, origin.Add(4*time.Millisecond))
	observe(origin.Add(2*time.Millisecond), origin.Add(4*time.Millisecond))
	if len(state.record.Errors) != 1 || state.record.FirstCorrect["text"].Value != nil {
		t.Fatal("a read already in flight counted as post-delete evidence")
	}
	observe(state.editWrite, origin.Add(5*time.Millisecond))
	observe(origin.Add(6*time.Millisecond), origin.Add(7*time.Millisecond))
	if first := state.record.FirstCorrect["text"].Value; first == nil || *first != 4 {
		t.Fatalf("wrong first post-send time: %+v", state.record.FirstCorrect["text"])
	}
}
