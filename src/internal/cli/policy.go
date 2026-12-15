package cli

import (
	"errors"
	"slices"

	"github.com/spf13/cobra"

	"github.com/quenchworks/unoom/src/internal/policy"
)

var (
	errPolicyAction = errors.New("--action must be Deny, Warn or Audit")
	errPolicyFormat = errors.New("--format must be vap, kyverno or gatekeeper")
)

func policyCmd() *cobra.Command {
	var namespace, action, format string
	c := &cobra.Command{
		Use:   "policy",
		Short: "Print an admission policy that keeps raised memory limits from going back down",
		Long: "policy finds the containers whose limits.memory unoom raised (the raised-memory-limits annotation)\n" +
			"and prints a policy that denies, warns about or audits a limits.memory set below the raised value.\n" +
			" --format vap (default): ValidatingAdmissionPolicy and binding, Kubernetes 1.30+, nothing to install.\n" +
			"--format kyverno: a policies.kyverno.io/v1 ValidatingPolicy (Kyverno 1.20+). --format gatekeeper: a\n" +
			"ConstraintTemplate on the CEL engine and its Constraint (Gatekeeper 3.16+; Audit becomes dryrun).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if action != "Deny" && action != "Warn" && action != "Audit" {
				return usageError{errPolicyAction}
			}
			if !slices.Contains(policy.Formats, format) {
				return usageError{errPolicyFormat}
			}
			_, dyn, err := clients()
			if err != nil {
				return err
			}
			fixed, err := policy.List(cmd.Context(), dyn, namespace)
			if err != nil {
				return err
			}
			if len(fixed) == 0 {
				return errors.New("no workload has had its memory limit raised yet")
			}
			b, err := policy.Render(fixed, action, format)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(b)
			return err
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "only this namespace (default all)")
	c.Flags().StringVar(&action, "action", "Warn", "Deny, Warn or Audit")
	c.Flags().StringVar(&format, "format", "vap", "vap, kyverno or gatekeeper")
	return c
}
