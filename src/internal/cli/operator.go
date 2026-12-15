package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/quenchworks/unoom/src/internal/operator"
)

func operatorCmd() *cobra.Command {
	var c operator.Config
	cmd := &cobra.Command{
		Use:   "operator",
		Short: "Cluster-wide: a MemoryReport per workload, alerts, and opt-in raising of limits.memory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if c.Threshold <= 0 || c.Threshold > 1 {
				return usageError{fmt.Errorf("--threshold must be in (0, 1], got %g", c.Threshold)}
			}
			if c.RaiseFactor <= 1 {
				return usageError{fmt.Errorf("--raise-factor must be above 1, got %g", c.RaiseFactor)}
			}
			if c.Headroom < 0 {
				return usageError{fmt.Errorf("--headroom must not be negative, got %g", c.Headroom)}
			}
			kube, dyn, err := clients()
			if err != nil {
				return err
			}
			c.Version = Version
			if c.Identity == "" {
				c.Identity, _ = os.Hostname()
			}
			return operator.Run(cmd.Context(), c, kube, dyn)
		},
	}
	f := cmd.Flags()
	f.StringVar(&c.AgentNamespace, "agent-namespace", env("POD_NAMESPACE", "default"), "namespace of the agent pods")
	f.StringVar(&c.AgentSelector, "agent-selector", "app.kubernetes.io/component=agent", "label selector of the agent pods")
	f.IntVar(&c.AgentPort, "agent-port", 9820, "agent HTTP port")
	f.StringVar(&c.Listen, "listen", ":9821", "address for /metrics and /healthz")
	f.DurationVar(&c.Interval, "interval", 30*time.Second, "how often to collect and reconcile")
	f.DurationVar(&c.Window, "window", time.Hour, "how much history a judgement uses: OOM kills and peaks inside it count")
	f.Float64Var(&c.Threshold, "threshold", 0.9, "share of limits.memory (0..1) at which a peak working set counts as living at the limit")
	f.Float64Var(&c.RaiseFactor, "raise-factor", 1.5, "multiplier for limits.memory on workloads annotated raise-memory-limit, one step per hurting judgement")
	f.Float64Var(&c.Headroom, "headroom", 0.25, "a raise also covers the peak working set plus this share, whichever is larger")
	f.StringVar(&c.OTLPEndpoint, "otlp-endpoint", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "OTLP/HTTP endpoint to push metrics to (e.g. http://otel-collector:4318); empty disables")
	f.StringVar(&c.AlertmanagerURL, "alertmanager-url", os.Getenv("ALERTMANAGER_URL"), "Alertmanager base URL for MemoryLimitOOMKilled and MemoryLimitNear alerts (e.g. http://alertmanager:9093); empty disables")
	f.StringSliceVar(&c.Namespaces, "namespaces", nil, "only watch these namespaces (comma-separated); default all")
	f.StringSliceVar(&c.ExcludeNamespaces, "exclude-namespaces", nil, "never watch these namespaces (comma-separated)")
	f.StringVar(&c.NamespaceSelector, "namespace-selector", "", "only watch namespaces whose labels match this selector (team=payments)")
	f.BoolVar(&c.LeaderElect, "leader-elect", false, "share a Lease with other replicas; only the holder reconciles")
	f.StringVar(&c.LeaseNamespace, "lease-namespace", env("POD_NAMESPACE", "default"), "namespace of the leader Lease")
	f.StringVar(&c.LeaseName, "lease-name", "unoom-operator", "name of the leader Lease")
	f.StringVar(&c.Identity, "identity", os.Getenv("POD_NAME"), "this replica's name in the Lease; default the hostname")
	return cmd
}
