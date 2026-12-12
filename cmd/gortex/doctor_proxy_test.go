package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
)

// Doctor reports the newest `gortex mcp` event and the newest abnormal one,
// reading across a rotation: here the abnormal disconnect sits in the
// rotated file and a normal exit is newer.
func TestDoctorJSONReportsProxyEvents(t *testing.T) {
	testenv.Sandbox(t)
	path := defaultProxyEventLogPath()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	older := &proxyEventLog{path: path, maxBytes: proxyEventLogMaxBytes}
	older.record(proxyEvent{At: base, Event: proxyEventDisconnect, Cause: "eof", PID: 7, DaemonVersion: "v0.64.14"})
	if err := platform.ReplaceFile(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	older.record(proxyEvent{At: base.Add(time.Minute), Event: proxyEventExit, Cause: "stdin_eof", PID: 7})

	env := doctorEnvironment()
	if env.ProxyLastEvent == nil || env.ProxyLastEvent.Event != proxyEventExit {
		t.Fatalf("proxy_last_event = %+v, want the exit", env.ProxyLastEvent)
	}
	if env.ProxyLastAbnormalEvent == nil || env.ProxyLastAbnormalEvent.Event != proxyEventDisconnect {
		t.Fatalf("proxy_last_abnormal_event = %+v, want the disconnect from the rotated file", env.ProxyLastAbnormalEvent)
	}
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"proxy_last_event":{`, `"proxy_last_abnormal_event":{`, `"cause":"eof"`} {
		if !bytes.Contains(body, []byte(key)) {
			t.Fatalf("doctor JSON lacks %s:\n%s", key, body)
		}
	}
	var buf bytes.Buffer
	printDoctorEnvironment(&buf, env)
	if !strings.Contains(buf.String(), "last abnormal mcp proxy event") || !strings.Contains(buf.String(), "disconnect (eof)") {
		t.Fatalf("doctor text lacks the abnormal event:\n%s", buf.String())
	}
}
