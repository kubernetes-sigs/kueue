/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package flags

import (
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// AddAllNamespacesFlagVar adds the --all-namespaces flag and binds it to target.
func AddAllNamespacesFlagVar(cmd *cobra.Command, target *bool) {
	cmd.Flags().BoolVarP(target, "all-namespaces", "A", false,
		"If present, list the requested object(s) across all namespaces. Namespace in current context is ignored even if specified with --namespace.")
}

// AddDryRunFlag adds dry-run flag to a command.
func AddDryRunFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().String(
		"dry-run",
		"none",
		`Must be "none", "server", or "client". If client strategy, only print the object that would be sent, without sending it. If server strategy, submit server-side request without persisting the resource.`,
	)
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("dry-run", cobra.FixedCompletions([]string{"none", "server", "client"}, cobra.ShellCompDirectiveNoFileComp)))
}

// AddPrintFlags adds print flags to a command and registers shell completion for --output.
func AddPrintFlags(cmd *cobra.Command, printFlags *genericclioptions.PrintFlags, extraFormats ...string) {
	printFlags.AddFlags(cmd)
	if cmd.Flags().Lookup("output") == nil {
		return
	}
	formats := append(printFlags.AllowedFormats(), extraFormats...)
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("output", cobra.FixedCompletions(formats, cobra.ShellCompDirectiveNoFileComp)))
}
