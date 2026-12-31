package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "no args prints usage",
			args:       nil,
			wantCode:   0,
			wantStdout: "Usage:",
		},
		{
			name:       "help flag prints usage",
			args:       []string{"--help"},
			wantCode:   0,
			wantStdout: "Usage:",
		},
		{
			name:       "version command prints dev",
			args:       []string{"version"},
			wantCode:   0,
			wantStdout: "synklor dev\n",
		},
		{
			name:       "version rejects extra args",
			args:       []string{"version", "extra"},
			wantCode:   2,
			wantStderr: "unexpected argument",
		},
		{
			name:       "unknown command returns error",
			args:       []string{"bogus"},
			wantCode:   2,
			wantStderr: "unknown command",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			gotCode := run(tc.args, &stdout, &stderr)
			if gotCode != tc.wantCode {
				t.Fatalf("run(%v) exit code = %d, want %d (stdout=%q stderr=%q)", tc.args, gotCode, tc.wantCode, stdout.String(), stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("run(%v) stdout = %q, want substring %q", tc.args, stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("run(%v) stderr = %q, want substring %q", tc.args, stderr.String(), tc.wantStderr)
			}
			if tc.wantStdout == "" && stdout.Len() != 0 {
				t.Errorf("run(%v) unexpected stdout = %q", tc.args, stdout.String())
			}
			if tc.wantStderr == "" && stderr.Len() != 0 {
				t.Errorf("run(%v) unexpected stderr = %q", tc.args, stderr.String())
			}
		})
	}
}
