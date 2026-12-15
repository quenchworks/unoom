package cli

import (
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/quenchworks/unoom/src/internal/agent"
)

func agentCmd() *cobra.Command {
	var c agent.Config
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Per node (DaemonSet): cgroup memory state joined with pods, served on /metrics and /report",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if c.Node == "" {
				return usageError{errNoNode}
			}
			kube, _, err := clients()
			if err != nil {
				return err
			}
			c.Version = Version
			return agent.Run(cmd.Context(), c, kube)
		},
	}
	f := cmd.Flags()
	f.StringVar(&c.Node, "node", os.Getenv("NODE_NAME"), "this node's name (downward API spec.nodeName)")
	f.StringVar(&c.CgroupRoot, "cgroup-root", env("CGROUP_ROOT", "/sys/fs/cgroup"), "cgroup mount to read (v2, or the v1 hierarchy root)")
	f.StringVar(&c.Listen, "listen", ":9820", "address for /metrics, /report and /healthz")
	f.DurationVar(&c.Interval, "interval", 10*time.Second, "how often to sample")
	f.StringVar(&c.OTLPEndpoint, "otlp-endpoint", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "OTLP/HTTP endpoint to push metrics to (e.g. http://otel-collector:4318); empty disables")
	return cmd
}
