// Package cli implements the k8shark command tree. The same binary is the
// control-plane (tap/clean/proxy/console), the hub server (hub) and the node
// agent (worker); the sub-command chooses the role.
package cli

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/pablocolson/k8shark/internal/config"
	"github.com/spf13/cobra"
)

var log *slog.Logger

func newLogger(w io.Writer, level, format string) (*slog.Logger, error) {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: l}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("invalid --log-format %q: want text or json", format)
	}
}

func rootCmd() *cobra.Command {
	var logLevel, logFormat string
	cmd := &cobra.Command{
		Use:   "k8shark",
		Short: "k8shark — cluster-wide network observability for Kubernetes",
		Long: "k8shark captures and reconstructs L7 traffic across a Kubernetes\n" +
			"cluster and streams it to a real-time dashboard.\n\n" +
			"Quick start:  k8shark tap",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			logger, err := newLogger(cmd.ErrOrStderr(), logLevel, logFormat)
			if err != nil {
				cmd.PrintErrln(err)
				return err
			}
			log = logger
			slog.SetDefault(log)
			return nil
		},
		Version: config.Ver(),
	}
	cmd.PersistentFlags().StringVar(&logLevel, "log-level", "info", "log level: debug|info|warn|error")
	cmd.PersistentFlags().StringVar(&logFormat, "log-format", "text", "log format on stderr: text|json")

	cmd.AddCommand(
		tapCmd(),
		cleanCmd(),
		proxyCmd(),
		consoleCmd(),
		versionCmd(),
		hubCmd(),
		workerCmd(),
		mcpCmd(),
	)
	return cmd
}

// Execute runs the root command.
func Execute() error {
	return rootCmd().Execute()
}
