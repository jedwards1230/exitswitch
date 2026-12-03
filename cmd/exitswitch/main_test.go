package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunFlags(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "version", args: []string{"--version"}, wantCode: 0, wantStdout: "dev\n"},
		{name: "unknown flag", args: []string{"--nope"}, wantCode: 2, wantStderr: "flag provided but not defined"},
		{name: "positional argument", args: []string{"extra"}, wantCode: 2, wantStderr: "unexpected arguments"},
		{name: "config flag", args: []string{"--config", missing}, wantCode: 1, wantStderr: "missing.yaml"},
		{name: "config env", env: map[string]string{"EXITSWITCH_CONFIG": missing}, wantCode: 1, wantStderr: "missing.yaml"},
		{name: "flag beats env", args: []string{"--config", missing}, env: map[string]string{"EXITSWITCH_CONFIG": "/elsewhere.yaml"}, wantCode: 1, wantStderr: "missing.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			getenv := func(k string) string { return tc.env[k] }
			code := run(t.Context(), tc.args, getenv, &stdout, &stderr)
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr %s)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && stdout.String() != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}
