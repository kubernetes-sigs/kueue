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

package passthrough

import (
	"errors"
	"fmt"
	"os/exec"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
)

func TestNewCommands(t *testing.T) {
	wantCmdOrder := []string{"get", "delete", "edit", "describe", "patch"}
	wantCommands := map[string]string{
		"get":      "Display a resource",
		"delete":   "Delete a resource",
		"edit":     "Edit a resource on the server",
		"describe": "Show details of a resource",
		"patch":    "Update fields of a resource",
	}

	wantTypes := []struct {
		name    string
		aliases []string
	}{
		{name: "workload", aliases: []string{"kwl", "kueueworkload", "kueueworkloads"}},
		{name: "clusterqueue", aliases: []string{"cq"}},
		{name: "localqueue", aliases: []string{"lq"}},
		{name: "resourceflavor", aliases: []string{"rf"}},
		{name: "cohort", aliases: []string{"co"}},
		{name: "topology", aliases: []string{"topo"}},
		{name: "admissioncheck", aliases: []string{"ac"}},
		{name: "workloadpriorityclass", aliases: []string{"wpc"}},
		{name: "multikueuecluster", aliases: []string{"mkc"}},
		{name: "multikueueconfig", aliases: []string{"mkconf"}},
		{name: "provisioningrequestconfig", aliases: []string{"prc"}},
	}

	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmds := NewCommands(cmdtesting.NewTestClientGetter(), streams)

	gotCmdNames := make([]string, len(cmds))
	cmdsByName := make(map[string]*cobra.Command, len(cmds))
	for i, cmd := range cmds {
		gotCmdNames[i] = cmd.Name()
		cmdsByName[cmd.Name()] = cmd
	}
	if diff := cmp.Diff(wantCmdOrder, gotCmdNames); diff != "" {
		t.Fatalf("NewCommands() top-level command names mismatch (-want,+got):\n%s", diff)
	}

	for name, wantShort := range wantCommands {
		t.Run(name, func(t *testing.T) {
			cmd := cmdsByName[name]
			if cmd.Short != wantShort {
				t.Errorf("command %q Short = %q, want %q", name, cmd.Short, wantShort)
			}

			subCmds := make(map[string]*cobra.Command, len(cmd.Commands()))
			for _, sub := range cmd.Commands() {
				subCmds[sub.Name()] = sub
			}
			if len(subCmds) != len(wantTypes) {
				t.Errorf("command %q returned %d subcommands, want %d", name, len(subCmds), len(wantTypes))
			}

			for _, wantType := range wantTypes {
				sub, ok := subCmds[wantType.name]
				if !ok {
					t.Errorf("command %q missing subcommand %q", name, wantType.name)
					continue
				}
				if diff := cmp.Diff(wantType.aliases, sub.Aliases); diff != "" {
					t.Errorf("subcommand %q %q aliases mismatch (-want,+got):\n%s", name, wantType.name, diff)
				}
				if sub.RunE == nil {
					t.Errorf("subcommand %q %q RunE should be non-nil", name, wantType.name)
				}
				if name == "delete" && wantType.name == "workload" {
					if sub.FParseErrWhitelist.UnknownFlags {
						t.Errorf("delete workload should use native command, not passthrough UnknownFlags")
					}
					wantSubShort := "Delete the given Workload and its corresponding Job"
					if sub.Short != wantSubShort {
						t.Errorf("delete workload Short = %q, want %q", sub.Short, wantSubShort)
					}
					continue
				}
				if !sub.FParseErrWhitelist.UnknownFlags {
					t.Errorf("subcommand %q %q should allow unknown flags for kubectl passthrough", name, wantType.name)
				}
				wantSubShort := fmt.Sprintf(`Pass-through "%s %s" to kubectl`, name, wantType.name)
				if sub.Short != wantSubShort {
					t.Errorf("subcommand %q %q Short = %q, want %q", name, wantType.name, sub.Short, wantSubShort)
				}
			}
		})
	}
}

func TestNewSubcommandMissingKubectl(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmds := NewCommands(cmdtesting.NewTestClientGetter(), streams)

	var getWorkload *cobra.Command
	for _, cmd := range cmds {
		if cmd.Name() == "get" {
			for _, sub := range cmd.Commands() {
				if sub.Name() == "workload" {
					getWorkload = sub
					break
				}
			}
		}
	}
	if getWorkload == nil {
		t.Fatal("expected get workload subcommand to exist")
	}

	err := getWorkload.RunE(getWorkload, nil)
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("RunE() error = %v, want errors.Is(_, exec.ErrNotFound)", err)
	}
	if !getWorkload.SilenceUsage {
		t.Error("expected SilenceUsage to be true after RunE failure")
	}
}
