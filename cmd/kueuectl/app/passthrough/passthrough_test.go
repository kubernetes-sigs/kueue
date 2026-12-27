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
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	kueuectltesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
)

func TestNewCommands(t *testing.T) {
	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmds := NewCommands(kueuectltesting.NewTestClientGetter(), streams)

	if len(cmds) != len(passThroughCommands) {
		t.Fatalf("NewCommands() returned %d commands, want %d", len(cmds), len(passThroughCommands))
	}

	cmdsByName := make(map[string]*cobra.Command, len(cmds))
	for _, cmd := range cmds {
		cmdsByName[cmd.Name()] = cmd
	}

	for _, ptCmd := range passThroughCommands {
		cmd, ok := cmdsByName[ptCmd.name]
		if !ok {
			t.Fatalf("missing top-level passthrough command %q", ptCmd.name)
		}
		if cmd.Short != ptCmd.short {
			t.Errorf("command %q Short = %q, want %q", ptCmd.name, cmd.Short, ptCmd.short)
		}

		subCmds := make(map[string]*cobra.Command, len(cmd.Commands()))
		for _, sub := range cmd.Commands() {
			subCmds[sub.Name()] = sub
		}

		for _, ptType := range passThroughTypes {
			sub, ok := subCmds[ptType.name]
			if !ok {
				t.Errorf("command %q missing subcommand %q", ptCmd.name, ptType.name)
				continue
			}
			if ptCmd.name == "delete" && ptType.name == "workload" {
				if sub.FParseErrWhitelist.UnknownFlags {
					t.Errorf("delete workload should use native command, not passthrough UnknownFlags")
				}
				continue
			}
			if !sub.FParseErrWhitelist.UnknownFlags {
				t.Errorf("subcommand %q %q should allow unknown flags for kubectl passthrough", ptCmd.name, ptType.name)
			}
			if diff := cmp.Diff(ptType.aliases, sub.Aliases); diff != "" {
				t.Errorf("subcommand %q %q aliases mismatch (-want,+got):\n%s", ptCmd.name, ptType.name, diff)
			}
		}
	}
}
