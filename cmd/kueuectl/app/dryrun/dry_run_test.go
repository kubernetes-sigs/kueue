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
	"strings"
	"testing"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

func TestGetStrategy(t *testing.T) {
	testCases := map[string]struct {
		flagValue *string
		want      Strategy
		wantErr   bool
	}{
		"client strategy": {
			flagValue: strPtr("client"),
			want:      Client,
		},
		"server strategy": {
			flagValue: strPtr("server"),
			want:      Server,
		},
		"none strategy": {
			flagValue: strPtr("none"),
			want:      None,
		},
		"invalid strategy returns error": {
			flagValue: strPtr("invalid"),
			wantErr:   true,
		},
		"missing dry-run flag returns error": {
			flagValue: nil,
			wantErr:   true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "test"}
			if tc.flagValue != nil {
				cmd.Flags().String("dry-run", *tc.flagValue, "")
			}

			got, err := GetStrategy(cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("GetStrategy() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("GetStrategy() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPrintFlagsWithStrategy(t *testing.T) {
	testCases := map[string]struct {
		strategy Strategy
		wantMsg  string
	}{
		"none keeps default message": {
			strategy: None,
			wantMsg:  "created",
		},
		"client appends client dry run": {
			strategy: Client,
			wantMsg:  "created (client dry run)",
		},
		"server appends server dry run": {
			strategy: Server,
			wantMsg:  "created (server dry run)",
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
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				ObjectMeta: metav1.ObjectMeta{Name: "cm1"},
			}
			if err := printer.PrintObj(obj, &buf); err != nil {
				t.Fatalf("PrintObj() returned unexpected error: %v", err)
			}
			if got := strings.TrimSpace(buf.String()); !strings.HasSuffix(got, tc.wantMsg) {
				t.Errorf("PrintObj() = %q, want suffix %q", got, tc.wantMsg)
			}
		})
	}
}

func strPtr(s string) *string {
	return &s
}
