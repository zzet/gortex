package platform

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func unquoteGoToolexecArg(s string) string {
	if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		return s[1 : len(s)-1]
	}
	return s
}

func TestQuoteGoToolexecArg(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		want      string
		roundTrip bool
	}{
		{
			name:      "plain_path",
			input:     `C:\Users\alice\AppData\Local\gortex\toolexec\wrapper.exe`,
			want:      `C:\Users\alice\AppData\Local\gortex\toolexec\wrapper.exe`,
			roundTrip: true,
		},
		{
			name:      "spaces",
			input:     `C:\Users\Jane Doe\AppData\Local\gortex\wrapper.exe`,
			want:      `"C:\Users\Jane Doe\AppData\Local\gortex\wrapper.exe"`,
			roundTrip: true,
		},
		{
			name:      "single_quote",
			input:     `C:\Users\O'Connor\AppData\Local\gortex\wrapper.exe`,
			want:      `"C:\Users\O'Connor\AppData\Local\gortex\wrapper.exe"`,
			roundTrip: true,
		},
		{
			name:      "tab",
			input:     "C:\\Users\\a\tb\\wrapper.exe",
			want:      "\"C:\\Users\\a\tb\\wrapper.exe\"",
			roundTrip: true,
		},
		{
			name:  "empty",
			input: "",
			want:  "",
		},
		{
			name:  "double_quote_rejected",
			input: `C:\Users\bad"path\wrapper.exe`,
			want:  "",
		},
		{
			name:  "newline_rejected",
			input: "C:\\Users\\bad\npath\\wrapper.exe",
			want:  "",
		},
		{
			name:  "carriage_return_rejected",
			input: "C:\\Users\\bad\rpath\\wrapper.exe",
			want:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := QuoteGoToolexecArg(tc.input)
			require.Equal(t, tc.want, got)
			if tc.roundTrip {
				require.Equal(t, tc.input, unquoteGoToolexecArg(got))
			}
		})
	}

	disabledCases := []struct {
		raw  string
		want bool
	}{
		{raw: "0", want: true},
		{raw: "off", want: true},
		{raw: "OFF", want: true},
		{raw: " false ", want: true},
		{raw: "1", want: false},
		{raw: "", want: false},
	}
	for _, tc := range disabledCases {
		require.Equal(t, tc.want, lowPriorityToolexecDisabled(tc.raw), "raw=%q", tc.raw)
	}
}

func TestLowPriorityToolexecEnvDisable(t *testing.T) {
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Empty(t, LowPriorityToolexec(canceledCtx))
	if runtime.GOOS != "windows" {
		require.Empty(t, LowPriorityToolexec(t.Context()))
	}
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "off")
	require.Empty(t, LowPriorityToolexec(t.Context()))
}
