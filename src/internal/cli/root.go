// Package cli is the unoom command tree.
package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/quenchworks/unoom/src/internal/top"
)

// Version is stamped at build time with -ldflags "-X github.com/quenchworks/unoom/src/internal/cli.Version=...".
var Version = "dev"

var (
	errInvalidTopFlags = errors.New("--limit must be positive")
	errNoNode          = errors.New("--node (or NODE_NAME) is required")
)

// Execute runs the command tree and returns the process exit code: 0 ok, 1 runtime error, 2 usage.
func Execute(ctx context.Context) int {
	root := &cobra.Command{
		Use:           "unoom",
		Short:         "Find Kubernetes containers killed by, or living at, their memory limits",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			lvl, _ := cmd.Flags().GetString("log-level")
			var l slog.Level
			if err := l.UnmarshalText([]byte(lvl)); err != nil {
				return usageError{fmt.Errorf("--log-level: %w", err)}
			}
			slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l})))
			return nil
		},
	}
	root.PersistentFlags().String("log-level", env("LOG_LEVEL", "info"), "debug, info, warn or error")
	root.AddCommand(agentCmd(), operatorCmd(), policyCmd(), probeCmd(), topCmd(), &cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) { fmt.Fprintln(cmd.OutOrStdout(), Version) },
	})
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if _, ok := err.(usageError); ok {
			return 2
		}
		return 1
	}
	return 0
}

type usageError struct{ error }

func topCmd() *cobra.Command {
	var (
		namespace string
		n         int
		since     time.Duration
	)
	c := &cobra.Command{
		Use:   "top",
		Short: "List the containers closest to, or killed by, their memory limit; no install needed",
		Long: "top reads every pod's status (OOMKilled last states and restarts) and every node's cAdvisor metrics\n" +
			"through the API server, and prints the containers ranked by OOM kills, then by working set against\n" +
			"limits.memory. It needs list on pods and nodes and get on nodes/proxy.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if n <= 0 {
				return usageError{errInvalidTopFlags}
			}
			kube, _, err := clients()
			if err != nil {
				return err
			}
			return top.Run(cmd.Context(), kube, namespace, since, n, cmd.OutOrStdout())
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "only this namespace (default all)")
	c.Flags().IntVar(&n, "limit", 20, "rows to print")
	c.Flags().DurationVar(&since, "since", 24*time.Hour, "count an OOM kill only if the container died within this window")
	return c
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// clients use the in-cluster service account, or KUBECONFIG / ~/.kube/config outside a cluster.
func clients() (kubernetes.Interface, dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), nil).ClientConfig()
		if err != nil {
			return nil, nil, fmt.Errorf("kubernetes config: %w", err)
		}
	}
	cfg.UserAgent = "unoom/" + Version
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	return kube, dyn, err
}
