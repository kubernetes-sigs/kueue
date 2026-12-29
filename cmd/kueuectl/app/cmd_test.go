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

package app

import (
	"testing"

	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	testingclock "k8s.io/utils/clock/testing"
)

func TestNewKueuectlCmd(t *testing.T) {
	wantSubcommands := []string{
		"create",
		"resume",
		"stop",
		"list",
		"get",
		"delete",
		"edit",
		"describe",
		"patch",
		"version",
	}
	wantPersistentFlags := []string{
		"namespace",
		"context",
		"cluster",
		"user",
	}

	t.Run("with nil ConfigFlags uses default config flags", func(t *testing.T) {
		streams, _, _, _ := genericiooptions.NewTestIOStreams()
		cmd := NewKueuectlCmd(KueuectlOptions{
			IOStreams: streams,
			Clock:     &testingclock.FakeClock{},
		})
		if cmd.Use != "kueuectl" {
			t.Errorf("Use = %q, want %q", cmd.Use, "kueuectl")
		}

		subCmds := make(map[string]bool, len(cmd.Commands()))
		for _, sub := range cmd.Commands() {
			subCmds[sub.Name()] = true
		}
		for _, name := range wantSubcommands {
			if !subCmds[name] {
				t.Errorf("missing expected subcommand %q", name)
			}
		}

		for _, flagName := range wantPersistentFlags {
			if cmd.PersistentFlags().Lookup(flagName) == nil {
				t.Errorf("missing expected persistent flag %q", flagName)
			}
		}
	})

	t.Run("with explicit ConfigFlags", func(t *testing.T) {
		streams, _, _, _ := genericiooptions.NewTestIOStreams()
		cfgFlags := genericclioptions.NewConfigFlags(true)
		cmd := NewKueuectlCmd(KueuectlOptions{
			ConfigFlags: cfgFlags,
			IOStreams:   streams,
			Clock:       &testingclock.FakeClock{},
		})
		if len(cmd.Commands()) != len(wantSubcommands) {
			t.Errorf("got %d subcommands, want %d", len(cmd.Commands()), len(wantSubcommands))
		}
	})

	t.Run("NewDefaultKueuectlCmd initializes root command", func(t *testing.T) {
		cmd := NewDefaultKueuectlCmd()
		if cmd == nil || cmd.Use != "kueuectl" {
			t.Fatalf("unexpected default command: %v", cmd)
		}
	})
}
