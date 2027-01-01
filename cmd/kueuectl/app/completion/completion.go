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

package completion

import (
	"slices"
	"strings"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
)

const (
	// completionLimit is the maximum number of names to offer.
	completionLimit = 100
	// completionPageSize is the kubectl default chunk size. Small pages would
	// reach the client-side rate limit when there are many objects.
	completionPageSize = 500
)

// completeNames returns up to completionLimit names that start with toComplete.
// It lists page by page, because the names filtered by listNames and by
// toComplete can be on any page. listNames returns the names on one page and
// its continue token.
func completeNames(toComplete string, listNames func(metav1.ListOptions) ([]string, string, error)) ([]string, cobra.ShellCompDirective) {
	validArgs := []string{}
	opts := metav1.ListOptions{Limit: completionPageSize}
	for {
		names, continueToken, err := listNames(opts)
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}
		for _, name := range names {
			if strings.HasPrefix(name, toComplete) {
				validArgs = append(validArgs, name)
			}
		}
		if len(validArgs) >= completionLimit {
			return validArgs[:completionLimit], cobra.ShellCompDirectiveNoFileComp
		}
		if continueToken == "" {
			return validArgs, cobra.ShellCompDirectiveNoFileComp
		}
		opts.Continue = continueToken
	}
}

// SingleArg wraps a completion function so that it offers no suggestions once
// a positional argument has already been provided. Use it for commands that
// accept exactly one positional argument, such as stop and resume. Do not use
// it for flag completion: there, args holds the positional arguments already
// typed, which are unrelated to the flag value being completed.
func SingleArg(fn func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective)) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return fn(cmd, args, toComplete)
	}
}

func NamespaceNameFunc(clientGetter clientgetter.ClientGetter) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		clientSet, err := clientGetter.K8sClientSet()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		return completeNames(toComplete, func(opts metav1.ListOptions) ([]string, string, error) {
			list, err := clientSet.CoreV1().Namespaces().List(cmd.Context(), opts)
			if err != nil {
				return nil, "", err
			}

			names := make([]string, len(list.Items))
			for i, ns := range list.Items {
				names[i] = ns.Name
			}

			return names, list.Continue, nil
		})
	}
}

func ContextsFunc(clientGetter clientgetter.ClientGetter) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		config, err := clientGetter.ToRawKubeConfigLoader().RawConfig()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var validArgs []string
		for name := range config.Contexts {
			if strings.HasPrefix(name, toComplete) {
				validArgs = append(validArgs, name)
			}
		}
		return validArgs, cobra.ShellCompDirectiveNoFileComp
	}
}

func ClustersFunc(clientGetter clientgetter.ClientGetter) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		config, err := clientGetter.ToRawKubeConfigLoader().RawConfig()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var validArgs []string
		for name := range config.Clusters {
			if strings.HasPrefix(name, toComplete) {
				validArgs = append(validArgs, name)
			}
		}
		return validArgs, cobra.ShellCompDirectiveNoFileComp
	}
}

func UsersFunc(clientGetter clientgetter.ClientGetter) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		config, err := clientGetter.ToRawKubeConfigLoader().RawConfig()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var validArgs []string
		for name := range config.AuthInfos {
			if strings.HasPrefix(name, toComplete) {
				validArgs = append(validArgs, name)
			}
		}
		return validArgs, cobra.ShellCompDirectiveNoFileComp
	}
}

func WorkloadNameFunc(clientGetter clientgetter.ClientGetter, activeStatus *bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		clientSet, err := clientGetter.KueueClientSet()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		namespace, _, err := clientGetter.ToRawKubeConfigLoader().Namespace()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		return completeNames(toComplete, func(opts metav1.ListOptions) ([]string, string, error) {
			list, err := clientSet.KueueV1beta2().Workloads(namespace).List(cmd.Context(), opts)
			if err != nil {
				return nil, "", err
			}

			if activeStatus != nil {
				filteredItems := make([]kueue.Workload, 0, len(list.Items))
				for _, wl := range list.Items {
					if ptr.Deref(wl.Spec.Active, true) == *activeStatus {
						filteredItems = append(filteredItems, wl)
					}
				}
				list.Items = filteredItems
			}

			var names []string
			for _, wl := range list.Items {
				if !slices.Contains(args, wl.Name) {
					names = append(names, wl.Name)
				}
			}

			return names, list.Continue, nil
		})
	}
}

func ClusterQueueNameFunc(clientGetter clientgetter.ClientGetter, activeStatus *bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		clientSet, err := clientGetter.KueueClientSet()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		return completeNames(toComplete, func(opts metav1.ListOptions) ([]string, string, error) {
			list, err := clientSet.KueueV1beta2().ClusterQueues().List(cmd.Context(), opts)
			if err != nil {
				return nil, "", err
			}

			if activeStatus != nil {
				filteredItems := make([]kueue.ClusterQueue, 0, len(list.Items))
				for _, cq := range list.Items {
					stopPolicy := ptr.Deref(cq.Spec.StopPolicy, kueue.None)
					if *activeStatus && stopPolicy == kueue.None {
						filteredItems = append(filteredItems, cq)
					} else if !*activeStatus && stopPolicy != kueue.None {
						filteredItems = append(filteredItems, cq)
					}
				}
				list.Items = filteredItems
			}

			names := make([]string, len(list.Items))
			for i, cq := range list.Items {
				names[i] = cq.Name
			}

			return names, list.Continue, nil
		})
	}
}

func LocalQueueNameFunc(clientGetter clientgetter.ClientGetter, activeStatus *bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		clientSet, err := clientGetter.KueueClientSet()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		namespace, _, err := clientGetter.ToRawKubeConfigLoader().Namespace()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		return completeNames(toComplete, func(opts metav1.ListOptions) ([]string, string, error) {
			list, err := clientSet.KueueV1beta2().LocalQueues(namespace).List(cmd.Context(), opts)
			if err != nil {
				return nil, "", err
			}

			if activeStatus != nil {
				filteredItems := make([]kueue.LocalQueue, 0, len(list.Items))
				for _, lq := range list.Items {
					stopPolicy := ptr.Deref(lq.Spec.StopPolicy, kueue.None)
					if *activeStatus && stopPolicy == kueue.None {
						filteredItems = append(filteredItems, lq)
					} else if !*activeStatus && stopPolicy != kueue.None {
						filteredItems = append(filteredItems, lq)
					}
				}
				list.Items = filteredItems
			}

			names := make([]string, len(list.Items))
			for i, lq := range list.Items {
				names[i] = lq.Name
			}

			return names, list.Continue, nil
		})
	}
}

func CohortNameFunc(clientGetter clientgetter.ClientGetter) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		clientSet, err := clientGetter.KueueClientSet()
		if err != nil {
			return []string{}, cobra.ShellCompDirectiveError
		}

		return completeNames(toComplete, func(opts metav1.ListOptions) ([]string, string, error) {
			list, err := clientSet.KueueV1beta2().Cohorts().List(cmd.Context(), opts)
			if err != nil {
				return nil, "", err
			}

			names := make([]string, len(list.Items))
			for i, c := range list.Items {
				names[i] = c.Name
			}

			return names, list.Continue, nil
		})
	}
}
