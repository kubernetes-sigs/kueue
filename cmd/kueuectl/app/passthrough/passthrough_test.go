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
	"os/exec"
	"testing"

	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
)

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
