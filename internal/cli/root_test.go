package cli

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestLogFormat(t *testing.T) {
	previousLog, previousDefault := log, slog.Default()
	t.Cleanup(func() {
		log = previousLog
		slog.SetDefault(previousDefault)
	})
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "default text"},
		{name: "JSON", args: []string{"--log-format=json"}},
		{name: "invalid", args: []string{"--log-format=yaml"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := rootCmd()
			ran := false
			cmd.AddCommand(&cobra.Command{
				Use: "emit-log",
				Run: func(*cobra.Command, []string) {
					ran = true
					log.Info("not logged")
					log.Warn("logging enabled", "component", "test")
				},
			})
			cmd.SetArgs(append([]string{"emit-log", "--log-level=warn"}, tt.args...))
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := cmd.Execute()
			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %s", &stdout)
			}
			switch tt.name {
			case "invalid":
				if err == nil || ran || !strings.Contains(stderr.String(), `invalid --log-format "yaml"`) {
					t.Fatalf("invalid format did not fail before running: ran=%t, err=%v, stderr=%s", ran, err, &stderr)
				}
			case "JSON":
				var record map[string]string
				if err != nil || json.Unmarshal(stderr.Bytes(), &record) != nil ||
					record["level"] != "WARN" || record["msg"] != "logging enabled" || record["component"] != "test" {
					t.Fatalf("expected one structured JSON warning: err=%v, stderr=%s", err, &stderr)
				}
			case "default text":
				if err != nil || !strings.Contains(stderr.String(), `level=WARN msg="logging enabled" component=test`) ||
					strings.Contains(stderr.String(), "not logged") {
					t.Fatalf("expected one text warning: err=%v, stderr=%s", err, &stderr)
				}
			}
		})
	}
}
