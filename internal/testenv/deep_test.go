package testenv

import "testing"

func TestDeepReadsTheSwitch(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"1", true},
		{"true", true},
	} {
		t.Setenv(DeepEnv, tc.value)
		if got := Deep(t); got != tc.want {
			t.Errorf("%s=%q: Deep() = %v, want %v", DeepEnv, tc.value, got, tc.want)
		}
	}
}

// fatalRecorder records Fatalf instead of stopping the test.
type fatalRecorder struct {
	testing.TB
	failed bool
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(string, ...any) { r.failed = true }

func TestDeepRefusesAnUnparsableValue(t *testing.T) {
	t.Setenv(DeepEnv, "yes please")
	r := &fatalRecorder{TB: t}
	if Deep(r) {
		t.Error("an unparsable value turned the deep scale on")
	}
	if !r.failed {
		t.Errorf("%s=%q did not fail the test", DeepEnv, "yes please")
	}
}
