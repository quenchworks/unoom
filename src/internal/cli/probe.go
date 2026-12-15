package cli

import (
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

// probeCmd backs the chart's helm test: the image has no shell or HTTP client, so the binary checks itself.
func probeCmd() *cobra.Command {
	var wait time.Duration
	cmd := &cobra.Command{
		Use:    "probe URL...",
		Short:  "Check that each URL answers 200",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, urls []string) error {
			c := &http.Client{Timeout: 10 * time.Second}
			for _, u := range urls {
				// the Services can route before the pods are ready
				deadline := time.Now().Add(wait)
				for {
					err := probe(cmd, c, u)
					if err == nil {
						break
					}
					if _, usage := err.(usageError); usage || time.Now().After(deadline) {
						return err
					}
					select {
					case <-cmd.Context().Done():
						return err
					case <-time.After(2 * time.Second):
					}
				}
				fmt.Fprintln(cmd.OutOrStdout(), "ok", u)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&wait, "wait", 90*time.Second, "keep retrying each URL this long")
	return cmd
}

func probe(cmd *cobra.Command, c *http.Client, u string) error {
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, u, nil)
	if err != nil {
		return usageError{err}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// a fresh cluster has no limited workloads, so the operator's /metrics can be empty and still healthy
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", u, resp.StatusCode)
	}
	return nil
}
