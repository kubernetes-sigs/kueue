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

package dryrun

import (
	"bytes"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

func TestGetStrategy(t *testing.T) {
	testCases := map[string]struct {
		flagValue *string
		want      Strategy
		wantErr   string
	}{
		"client strategy": {
			flagValue: new("client"),
			want:      Client,
		},
		"server strategy": {
			flagValue: new("server"),
			want:      Server,
		},
		"none strategy": {
			flagValue: new("none"),
			want:      None,
		},
		"invalid strategy returns error": {
			flagValue: new("invalid"),
			want:      None,
			wantErr:   `invalid dry-run value (invalid). Must be "none", "server", or "client"`,
		},
		"missing dry-run flag returns error": {
			flagValue: nil,
			want:      None,
			wantErr:   `flag "dry-run" does not exist`,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "test"}
			if tc.flagValue != nil {
				cmd.Flags().String("dry-run", *tc.flagValue, "")
			}

			got, err := GetStrategy(cmd)
			var gotErrStr string
			if err != nil {
				gotErrStr = err.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected strategy (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestPrintFlagsWithStrategy(t *testing.T) {
	testCases := map[string]struct {
		strategy Strategy
		wantOut  string
	}{
		"none keeps default message": {
			strategy: None,
			wantOut:  "configmap/cm1 created\n",
		},
		"client appends client dry run": {
			strategy: Client,
			wantOut:  "configmap/cm1 created (client dry run)\n",
		},
		"server appends server dry run": {
			strategy: Server,
			wantOut:  "configmap/cm1 created (server dry run)\n",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			printFlags := genericclioptions.NewPrintFlags("created")
			if err := PrintFlagsWithStrategy(printFlags, tc.strategy); err != nil {
				t.Fatalf("PrintFlagsWithStrategy() returned unexpected error: %v", err)
			}
			printer, err := printFlags.ToPrinter()
			if err != nil {
				t.Fatalf("ToPrinter() returned unexpected error: %v", err)
			}
			var buf bytes.Buffer
			obj := &corev1.ConfigMap{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "cm1",
			}
			if err := printer.PrintObj(obj, &buf); err != nil {
				t.Fatalf("PrintObj() returned unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantOut, buf.String()); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}
		})
	}
}
